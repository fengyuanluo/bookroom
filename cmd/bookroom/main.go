// Command bookroom runs the BookRoom server and its maintenance commands.
//
//	bookroom [serve]                       run the server
//	bookroom import [-shelf S] [-user U] PATH...   ingest files or directories
//	bookroom user add [-admin] [-email E] NAME     create an account (password from BOOKROOM_PASSWORD or stdin)
//	bookroom user passwd NAME                      set a password
//	bookroom user list                             list accounts
//	bookroom backup FILE                           copy the database while the server runs
//	bookroom version
package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"bookroom/internal/auth"
	"bookroom/internal/blobstore"
	"bookroom/internal/config"
	"bookroom/internal/httpapi"
	"bookroom/internal/kosync"
	"bookroom/internal/legado"
	"bookroom/internal/legadoworker"
	"bookroom/internal/library"
	"bookroom/internal/opds"
	"bookroom/internal/readest"
	"bookroom/internal/scrape"
	_ "bookroom/internal/scrape/all"
	"bookroom/internal/serial"
	"bookroom/internal/stats"
	"bookroom/internal/store"
)

// version is set at build time: -ldflags "-X main.version=v1.2.3".
var version = "dev"

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "bookroom:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	cmd := "serve"
	if len(args) > 0 {
		cmd, args = args[0], args[1:]
	}
	switch cmd {
	case "version", "-v", "--version":
		fmt.Println(version)
		return nil
	case "help", "-h", "--help":
		fmt.Println(usage)
		return nil
	case "legado-worker":
		ctx, stop := signalContext()
		defer stop()
		hosts, memMiB, maxConc := legadoworker.ParseWorkerEnv()
		return legadoworker.RunWorker(ctx, hosts, memMiB, maxConc)
	}
	ctx, stop := signalContext()
	defer stop()
	app, err := open(ctx)
	if err != nil {
		return err
	}
	defer app.store.Close()
	switch cmd {
	case "serve":
		return app.serve(ctx)
	case "import":
		return app.importCmd(ctx, args)
	case "repair-metadata":
		return app.repairMetadataCmd(ctx, args)
	case "user":
		return app.userCmd(ctx, args)
	case "backup":
		if len(args) != 1 {
			return errors.New("backup: give the target FILE (it must not exist)")
		}
		if err := app.store.Backup(ctx, args[0]); err != nil {
			return fmt.Errorf("backup: %w", err)
		}
		if app.cfg.StorageBackend == string(blobstore.BackendS3) {
			fmt.Println("database copied to", args[0], "- books, covers and objects are stored in S3")
		} else {
			fmt.Println("database copied to", args[0], "- also back up the library, covers and objects directories")
		}
		return nil
	}
	return fmt.Errorf("unknown command %q\n%s", cmd, usage)
}

const usage = `usage:
  bookroom [serve]
  bookroom import [-shelf PATH] [-user NAME] FILE_OR_DIR...
  bookroom repair-metadata [--dry-run] [--clean-metadata] [--compress-serial-chapters] [--vacuum] [--requeue-scrape --limit N --stagger 2s]
  bookroom user add [-admin] [-email ADDR] NAME     (password: $BOOKROOM_PASSWORD or stdin)
  bookroom user passwd NAME                         (password: $BOOKROOM_PASSWORD or stdin)
  bookroom user list
  bookroom backup FILE
  bookroom version
Configuration comes from BOOKROOM_* environment variables (docs/operations.md).`

type app struct {
	cfg           *config.Config
	log           *slog.Logger
	memLimitBytes int64
	store         *store.Store
	blobs         blobstore.Store
	auth          *auth.Service
	lib           *library.Service
	scrape        *scrape.Service
	storage       *readest.Storage
}

func newLogger(cfg *config.Config) *slog.Logger {
	var level slog.Level
	if err := level.UnmarshalText([]byte(cfg.LogLevel)); err != nil {
		level = slog.LevelInfo
	}
	opts := &slog.HandlerOptions{Level: level}
	if cfg.LogFormat == "json" {
		return slog.New(slog.NewJSONHandler(os.Stderr, opts))
	}
	return slog.New(slog.NewTextHandler(os.Stderr, opts))
}

func openBlobStore(cfg *config.Config) (blobstore.Store, error) {
	if cfg.StorageBackend == string(blobstore.BackendS3) {
		return blobstore.NewS3(blobstore.S3Config{
			Endpoint:       cfg.S3Endpoint,
			PublicEndpoint: cfg.S3PublicEndpoint,
			Region:         cfg.S3Region,
			Bucket:         cfg.S3Bucket,
			PathStyle:      cfg.S3PathStyle,
			PresignTTL:     cfg.S3PresignTTL,
			Prefix:         cfg.S3Prefix,
		}.WithCredentials(cfg.S3AccessKey, cfg.S3SecretKey))
	}
	return blobstore.NewLocal(cfg.DataDir)
}

func open(ctx context.Context) (*app, error) {
	cfg, err := config.Load()
	if err != nil {
		return nil, err
	}
	log := newLogger(cfg)
	memLimitBytes := auth.ConfigureMemoryLimit(0.5, nil)
	blobs, err := openBlobStore(cfg)
	if err != nil {
		return nil, err
	}
	st, err := store.Open(ctx, cfg.DBPath())
	if err != nil {
		return nil, err
	}
	lib, err := library.NewWithBlobStore(st, cfg.DataDir, cfg.MaxUpload, cfg.ScrapeAuto, blobs)
	if err != nil {
		st.Close()
		return nil, err
	}
	if err := lib.ConfigureHotCache(cfg.HotCacheMaxBytes); err != nil {
		st.Close()
		return nil, err
	}
	storage, err := readest.NewStorage(st, lib, cfg.DataDir, cfg.StorageSecret)
	if err != nil {
		st.Close()
		return nil, err
	}
	authSvc := auth.New(st, cfg.JWTSecret, cfg.AccessTTL, cfg.RefreshTTL, nil)
	authSvc.SetRefreshGrace(cfg.RefreshGrace)
	a := &app{
		cfg: cfg, log: log, memLimitBytes: memLimitBytes, store: st, blobs: blobs, lib: lib, storage: storage,
		auth: authSvc,
	}
	sc, err := scrape.BuildFromRegistry(st, lib, cfg.ScrapeInterval, log, cfg)
	if err != nil {
		st.Close()
		return nil, err
	}
	a.scrape = sc
	lib.OnScrapeQueued = a.scrape.Wake
	return a, nil
}

func (a *app) serve(ctx context.Context) error {
	if a.memLimitBytes > 0 {
		a.log.Info("configured GOMEMLIMIT from host/cgroup memory", "ratio", 0.5, "limitBytes", a.memLimitBytes)
	}
	if created, err := a.auth.EnsureAdmin(ctx, a.cfg.AdminUser, a.cfg.AdminPassword); err != nil {
		return fmt.Errorf("bootstrap admin: %w", err)
	} else if created {
		a.log.Info("created bootstrap admin", "user", a.cfg.AdminUser)
	}
	if n, _ := a.store.Q.CountUsers(ctx); n == 0 {
		a.log.Warn("no accounts yet: run `bookroom user add -admin NAME` or set BOOKROOM_ADMIN_USER/BOOKROOM_ADMIN_PASSWORD")
	}
	legadoRepo := legado.NewRepo(a.store, a.cfg.TrustedSourceHosts)
	stateQueue := newSourceStateQueue(legadoRepo, a.log)
	defer stateQueue.Close()
	workerSup := legadoworker.NewSupervisor(legadoworker.Options{
		TrustedHosts:   a.cfg.TrustedSourceHosts,
		MemLimitMiB:    a.cfg.LegadoMemLimitMiB,
		HardRSSMiB:     a.cfg.LegadoHardRSSMiB,
		MaxConcurrency: a.cfg.LegadoMaxConcurrency,
		OnStateChange:  stateQueue.Enqueue,
	})
	defer workerSup.Close()
	serialSvc := serial.New(a.store, a.cfg.DataDir)
	serialSvc.ConfigureBlobStore(a.blobs)
	serialSvc.ConfigureHotCache(a.lib.HotCache())
	serialSvc.ConfigureAutoScrape(a.cfg.ScrapeAuto, a.lib.WakeScrape)

	srv, err := httpapi.New(httpapi.Deps{
		Cfg: a.cfg, Store: a.store, Auth: a.auth, Lib: a.lib, Sync: readest.NewSync(a.store), Storage: a.storage,
		Replicas: readest.NewReplicas(a.store), Vocabulary: readest.NewVocabulary(a.store),
		Kosync: kosync.New(a.store), OPDS: &opds.Catalog{Lib: a.lib},
		Stats: stats.New(a.store), Scrape: a.scrape,
		Legado: legadoRepo, Worker: workerSup, Serial: serialSvc,
		Log: a.log, Version: version,
		DiscoverImportConcurrency:      a.cfg.DiscoverImportConcurrency,
		DiscoverSearchMaxSources:       a.cfg.DiscoverSearchMaxSources,
		DiscoverSearchTimeout:          a.cfg.DiscoverSearchTimeout,
		DiscoverSearchPerSourceTimeout: a.cfg.DiscoverSearchPerSourceTimeout,
		DiscoverSearchConcurrency:      a.cfg.DiscoverSearchConcurrency,
	})
	if err != nil {
		return err
	}
	defer srv.Close()
	bgCtx, bgCancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	if a.cfg.ScrapeAuto {
		wg.Add(1)
		go func() {
			defer wg.Done()
			a.scrape.Run(bgCtx)
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		a.housekeeping(bgCtx)
	}()
	wg.Add(1)
	go func() {
		defer wg.Done()
		a.ruleSubScheduler(bgCtx, legadoRepo, workerSup, srv.InvalidateDiscoverKindsCache)
	}()
	defer func() {
		bgCancel()
		if !waitGroupTimeout(&wg, 5*time.Second) {
			a.log.Warn("background goroutines did not stop within 5s; continuing shutdown")
		}
		a.storage.Close()
		a.auth.Close()
	}()
	// Request contexts derive from serveCtx (not the signal ctx) so shutdown
	// can grant a short grace period, then abort long tasks explicitly (F-19).
	serveCtx, serveCancel := context.WithCancel(context.Background())
	defer serveCancel()
	hs := &http.Server{
		Addr:              a.cfg.Addr,
		Handler:           srv.Handler(),
		BaseContext:       func(net.Listener) context.Context { return serveCtx },
		ReadHeaderTimeout: 15 * time.Second,
		MaxHeaderBytes:    64 << 10, // F-52: bound slow/oversized headers
		ReadTimeout:       60 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       2 * time.Minute,
	}
	errc := make(chan error, 1)
	go func() { errc <- hs.ListenAndServe() }()
	a.log.Info("bookroom listening", "addr", a.cfg.Addr, "data", a.cfg.DataDir, "storage", a.cfg.StorageBackend, "version", version)
	select {
	case err := <-errc:
		serveCancel()
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
	}
	a.log.Info("shutting down")
	forced, err := shutdownHTTPServer(hs, serveCancel, 5*time.Second, 20*time.Second)
	if forced {
		a.log.Warn("http shutdown forced after deadline; long tasks were aborted")
	}
	return err
}

// housekeeping removes expired refresh tokens and stale upload spools and refreshes planner statistics
// once an hour.
func (a *app) housekeeping(ctx context.Context) {
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	for {
		_ = a.store.WQ.DeleteExpiredRefreshTokens(ctx, time.Now().UnixMilli())
		_ = a.auth.PruneExpiredJTIs(ctx)
		if err := a.store.Optimize(ctx); err != nil && ctx.Err() == nil {
			a.log.Warn("optimize database", "err", err)
		}
		entries, _ := os.ReadDir(a.lib.TmpDir())
		for _, e := range entries {
			if info, err := e.Info(); err == nil && time.Since(info.ModTime()) > 24*time.Hour {
				os.Remove(filepath.Join(a.lib.TmpDir(), e.Name()))
			}
		}
		a.storage.SweepPendingPurges(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// ruleSubScheduler periodically refreshes RuleSub subscriptions with autoUpdate=true honoring backoff & updateInterval.
func (a *app) ruleSubScheduler(ctx context.Context, repo *legado.Repo, worker *legadoworker.Supervisor, onRefreshed func()) {
	t := time.NewTicker(10 * time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			a.runDueRuleSubTick(ctx, time.Now().Unix(), repo, worker.FetchRuleSubConditional, onRefreshed)
		}
	}
}

const ruleSubRefreshConcurrency = 3

func (a *app) runDueRuleSubTick(
	ctx context.Context,
	now int64,
	repo *legado.Repo,
	fetchSub func(context.Context, legado.RuleSub) (legado.RuleSubFetchResult, error),
	onRefreshed func(),
) {
	subs, err := repo.ListRuleSubs(ctx)
	if err != nil {
		return
	}
	var due []legado.RuleSub
	for _, sub := range subs {
		if sub.IsDueAutoUpdate(now) {
			due = append(due, sub)
		}
	}
	if len(due) == 0 {
		return
	}
	sem := make(chan struct{}, ruleSubRefreshConcurrency)
	var wg sync.WaitGroup
	var refreshedCount atomic.Int32
	for _, sub := range due {
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			wg.Wait()
			return
		}
		wg.Add(1)
		go func(sub legado.RuleSub) {
			defer wg.Done()
			defer func() { <-sem }()
			rctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
			res, rerr := repo.RefreshRuleSubConditional(rctx, sub.ID, fetchSub)
			cancel()
			if rerr != nil {
				a.log.Warn("rule sub auto-update failed", "sub", sub.Name, "failCount", sub.FailCount+1, "err", rerr)
				return
			}
			if !res.NotModified {
				refreshedCount.Add(1)
			}
			if !sub.SilentUpdate {
				a.log.Info("rule sub auto-updated", "sub", sub.Name, "imported", res.Imported, "skipped", res.Skipped, "notModified", res.NotModified, "failed", res.Failed)
			}
		}(sub)
	}
	wg.Wait()
	if onRefreshed != nil {
		for range int(refreshedCount.Load()) {
			onRefreshed()
		}
	}
}

func (a *app) importCmd(ctx context.Context, args []string) error {
	fset := flag.NewFlagSet("import", flag.ContinueOnError)
	shelf := fset.String("shelf", "", "shelf for the imported books (for -user)")
	userName := fset.String("user", "", "account whose shelf receives the books")
	if err := fset.Parse(args); err != nil {
		return err
	}
	if fset.NArg() == 0 {
		return errors.New("import: give at least one file or directory")
	}
	opts := library.IngestOptions{}
	if *userName != "" {
		u, err := a.store.Q.GetUserByLogin(ctx, *userName)
		if err != nil {
			return fmt.Errorf("import: no user %q", *userName)
		}
		opts.AddedBy, opts.Shelf = u.ID, *shelf
	} else if *shelf != "" {
		return errors.New("import: -shelf needs -user")
	}
	var files []string
	for _, root := range fset.Args() {
		targetInfo, err := os.Stat(root)
		if err != nil {
			return err
		}
		walkRoot := filepath.Clean(root)
		if lstat, lerr := os.Lstat(root); lerr == nil && lstat.Mode()&fs.ModeSymlink != 0 && targetInfo.IsDir() {
			resolved, rerr := filepath.EvalSymlinks(root)
			if rerr != nil {
				return rerr
			}
			walkRoot = filepath.Clean(resolved)
		}
		err = filepath.WalkDir(walkRoot, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if path != walkRoot && strings.HasPrefix(d.Name(), ".") {
				if d.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			if d.IsDir() {
				return nil
			}
			if _, ok := library.FormatOf(path); !ok {
				return nil
			}
			files = append(files, path)
			return nil
		})
		if err != nil {
			return err
		}
	}
	slices.SortStableFunc(files, library.CompareFormatPaths)
	var added, newWorks, attachedWorks, existing, failed int
	for _, path := range files {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		b, createdFile, createdWork, err := a.lib.IngestFileDetailed(ctx, path, opts)
		switch {
		case err != nil:
			failed++
			fmt.Fprintf(os.Stderr, "FAIL  %s: %v\n", path, err)
		case createdFile:
			added++
			if createdWork {
				newWorks++
			} else {
				attachedWorks++
			}
			fmt.Printf("ADD   %s  %s\n", b.Hash, path)
		default:
			existing++
		}
	}
	fmt.Printf("imported %d files (%d new works, %d attached to existing works), already present %d, failed %d\n",
		added, newWorks, attachedWorks, existing, failed)
	if err := a.store.Optimize(ctx); err != nil {
		return err
	}
	if failed > 0 {
		return fmt.Errorf("%d file(s) failed to import", failed)
	}
	return nil
}

func readPassword() (string, error) {
	if p := os.Getenv("BOOKROOM_PASSWORD"); p != "" {
		return p, nil
	}
	fmt.Fprint(os.Stderr, "password: ")
	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if err != nil && line == "" {
		return "", errors.New("no password given")
	}
	return strings.TrimRight(line, "\r\n"), nil
}

func (a *app) userCmd(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return errors.New(usage)
	}
	switch args[0] {
	case "add":
		fset := flag.NewFlagSet("user add", flag.ContinueOnError)
		admin := fset.Bool("admin", false, "grant admin rights")
		email := fset.String("email", "", "e-mail address (also accepted as login)")
		if err := fset.Parse(args[1:]); err != nil {
			return err
		}
		if fset.NArg() != 1 {
			return errors.New("user add: give exactly one NAME")
		}
		pw, err := readPassword()
		if err != nil {
			return err
		}
		u, err := a.auth.CreateUser(ctx, fset.Arg(0), pw, *email, *admin)
		if err != nil {
			return err
		}
		fmt.Printf("created %s (%s) admin=%v\n", u.Username, u.ID, u.IsAdmin)
	case "passwd":
		if len(args) != 2 {
			return errors.New("user passwd: give exactly one NAME")
		}
		u, err := a.store.Q.GetUserByLogin(ctx, args[1])
		if err != nil {
			return fmt.Errorf("no user %q", args[1])
		}
		pw, err := readPassword()
		if err != nil {
			return err
		}
		if err := a.auth.SetPassword(ctx, u.ID, pw); err != nil {
			return err
		}
		fmt.Println("password updated")
	case "list":
		users, err := a.auth.ListUsers(ctx)
		if err != nil {
			return err
		}
		for _, u := range users {
			fmt.Printf("%s\t%s\tadmin=%v\t%s\n", u.ID, u.Username, u.IsAdmin, u.CreatedAt.Format(time.RFC3339))
		}
	default:
		return fmt.Errorf("unknown user command %q", args[0])
	}
	return nil
}

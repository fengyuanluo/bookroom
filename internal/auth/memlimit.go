package auth

import (
	"bufio"
	"log/slog"
	"math"
	"os"
	"runtime/debug"
	"strconv"
	"strings"
)

const minAutoMemoryLimitBytes int64 = 128 << 20

// ConfigureMemoryLimit applies a soft Go memory limit derived from the container cgroup or host
// RAM when GOMEMLIMIT is not already set, returning the configured limit in bytes (or 0 if unchanged).
func ConfigureMemoryLimit(ratio float64, log *slog.Logger) int64 {
	if strings.TrimSpace(os.Getenv("GOMEMLIMIT")) != "" || ratio <= 0 {
		return 0
	}
	if cur := debug.SetMemoryLimit(-1); cur > 0 && cur < math.MaxInt64 {
		return 0
	}
	totalBytes := detectContainerOrHostMemoryBytes()
	if totalBytes <= 0 {
		return 0
	}
	limit := max(minAutoMemoryLimitBytes, int64(float64(totalBytes)*ratio))
	debug.SetMemoryLimit(limit)
	if log != nil {
		log.Info("configured GOMEMLIMIT from host/cgroup memory", "ratio", ratio, "limitBytes", limit)
	}
	return limit
}

// MemLimitMiB returns the active GOMEMLIMIT in MiB (or half detected container/host RAM when unset).
func MemLimitMiB() int64 {
	if cur := debug.SetMemoryLimit(-1); cur > 0 && cur < math.MaxInt64 {
		return max(1, cur>>20)
	}
	if total := detectContainerOrHostMemoryBytes(); total > 0 {
		return max(1, (total/2)>>20)
	}
	return 320
}

func argon2ConcurrencyCap(memLimitMiB int64) int {
	return max(1, min(4, int(memLimitMiB/160)))
}

func detectContainerOrHostMemoryBytes() int64 {
	return detectMemoryBytesFromPaths(
		"/sys/fs/cgroup/memory.max",
		"/sys/fs/cgroup/memory/memory.limit_in_bytes",
		"/proc/meminfo",
	)
}

func detectMemoryBytesFromPaths(cgroupV2Path, cgroupV1Path, meminfoPath string) int64 {
	const ceiling = int64(1) << 50 // ignore kernel "unlimited" sentinel (~8EiB)
	for _, p := range []string{cgroupV2Path, cgroupV1Path} {
		if p == "" {
			continue
		}
		raw, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		txt := strings.TrimSpace(string(raw))
		if txt == "" || txt == "max" {
			continue
		}
		if n, err := strconv.ParseInt(txt, 10, 64); err == nil && n > 0 && n < ceiling {
			return n
		}
	}
	if meminfoPath == "" {
		return 0
	}
	f, err := os.Open(meminfoPath)
	if err != nil {
		return 0
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := sc.Text()
		if !strings.HasPrefix(line, "MemTotal:") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) >= 2 {
			if kb, err := strconv.ParseInt(fields[1], 10, 64); err == nil && kb > 0 {
				return kb * 1024
			}
		}
		break
	}
	return 0
}

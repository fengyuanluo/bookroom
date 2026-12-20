package httpapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"bookroom/internal/apperr"
	"bookroom/internal/legado"
)

func TestAudioStreamSSRFAndRedirectBlock(t *testing.T) {
	// Untrusted audioHTTP with allowLoopback=false must block loopback URLs even with a valid token.
	s := &Server{
		audioGrants: newAudioGrantStore("test-secret-0123456789abcdef"),
		audioHTTP:   newAudioStreamHTTP(false, nil),
	}

	tok, err := s.audioGrants.mint(audioStreamGrant{
		URL:       "http://127.0.0.1:1/secret.mp3",
		Method:    http.MethodGet,
		IsTrusted: false,
		ExpiresAt: time.Now().Add(time.Hour),
	})
	require.NoError(t, err)

	_, serr := s.serveAudioStream(context.Background(), tok, false)
	require.Error(t, serr)
	ae, ok := apperr.As(serr)
	require.True(t, ok, "expected apperr, got %v", serr)
	require.Equal(t, http.StatusForbidden, ae.Status)
	require.Equal(t, "ssrf_blocked", ae.Code)

	// Even with IsTrusted=true, a target NOT matching TrustedOrigin must fall back to untrusted guard and block loopback.
	tokCross, err := s.audioGrants.mint(audioStreamGrant{
		URL:           "http://127.0.0.1:1/secret.mp3",
		Method:        http.MethodGet,
		IsTrusted:     true,
		TrustedOrigin: "https://trusted.example.com",
		ExpiresAt:     time.Now().Add(time.Hour),
	})
	require.NoError(t, err)
	_, serr = s.serveAudioStream(context.Background(), tokCross, false)
	require.Error(t, serr)
	ae, ok = apperr.As(serr)
	require.True(t, ok)
	require.Equal(t, http.StatusForbidden, ae.Status)

	// Redirect from allowed server to non-whitelisted loopback must be blocked with 403.
	var redirSrv *httptest.Server
	redirSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://127.0.0.1:1/secret.mp3", http.StatusFound)
	}))
	defer redirSrv.Close()
	host := redirSrv.Listener.Addr().String()
	s2 := &Server{
		audioGrants: newAudioGrantStore("test-secret-0123456789abcdef"),
		audioHTTP:   newAudioStreamHTTP(false, []string{host}),
	}
	tokRedir, err := s2.audioGrants.mint(audioStreamGrant{
		URL:           redirSrv.URL + "/start.mp3",
		Method:        http.MethodGet,
		IsTrusted:     true,
		TrustedOrigin: redirSrv.URL,
		ExpiresAt:     time.Now().Add(time.Hour),
	})
	require.NoError(t, err)
	_, serr = s2.serveAudioStream(context.Background(), tokRedir, false)
	require.Error(t, serr)
	ae, ok = apperr.As(serr)
	require.True(t, ok)
	require.Equal(t, http.StatusForbidden, ae.Status)

	// Expired token must be rejected with 403.
	tokExp, err := s.audioGrants.mint(audioStreamGrant{
		URL:       "https://cdn.example.com/1.mp3",
		Method:    http.MethodGet,
		ExpiresAt: time.Now().Add(-time.Second),
	})
	require.NoError(t, err)
	_, serr = s.serveAudioStream(context.Background(), tokExp, false)
	require.Error(t, serr)
	ae, ok = apperr.As(serr)
	require.True(t, ok)
	require.Equal(t, http.StatusForbidden, ae.Status)

	// Silence unused import guard if refactored.
	require.Equal(t, "audio/mpeg", legado.InferAudioMimeType("/a.mp3"))
}

package managedproxy

import (
	"context"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
)

func TestFlushNetworkStateCallsFakeIPAndConnectionsAndIgnores404(t *testing.T) {
	profile := t.TempDir()
	sock := Socket(profile)
	if err := os.MkdirAll(filepath.Dir(sock), 0700); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	var mu sync.Mutex
	var calls []string
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls = append(calls, r.Method+" "+r.URL.Path)
		mu.Unlock()
		if r.URL.Path == "/cache/fakeip/flush" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()

	FlushNetworkState(context.Background(), profile)

	mu.Lock()
	got := slices.Clone(calls)
	mu.Unlock()
	want := []string{"POST /cache/fakeip/flush", "DELETE /connections"}
	if !slices.Equal(got, want) {
		t.Fatalf("FlushNetworkState calls=%v want=%v", got, want)
	}

	// Missing socket returns cleanly without panic.
	FlushNetworkState(context.Background(), t.TempDir())
}

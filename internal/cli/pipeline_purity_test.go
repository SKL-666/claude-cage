//go:build !cage_cloud

package cli

import (
	"bytes"
	"os"
	"strings"
	"testing"
)

func TestStatusOutRoutesPipedStdoutToStderr(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()

	var stderr bytes.Buffer
	s := &start{
		app: &app{
			io: IO{Stdout: w, Stderr: &stderr},
		},
	}
	out := s.statusOut()
	if out != &stderr {
		t.Fatal("piped non-TTY *os.File stdout must route startup status to stderr")
	}
	_, _ = out.Write([]byte("Starting VM 'demo'...\n"))
	if !strings.Contains(stderr.String(), "Starting VM") {
		t.Fatalf("expected notice in stderr, got %q", stderr.String())
	}
}

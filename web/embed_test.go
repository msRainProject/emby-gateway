package web

import (
	"io/fs"
	"strings"
	"testing"
)

func TestDistFSContainsIndexHTML(t *testing.T) {
	dist, err := DistFS()
	if err != nil {
		t.Fatalf("DistFS() returned error: %v", err)
	}

	data, err := fs.ReadFile(dist, "index.html")
	if err != nil {
		t.Fatalf("expected embedded build/index.html, got error: %v", err)
	}
	if !strings.Contains(string(data), "<title>Relay") {
		t.Fatalf("unexpected index.html contents")
	}
}

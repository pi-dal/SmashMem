package importers_test

import (
	"context"
	"github.com/pi-dal/smashmem/internal/importers"
	"os"
	"path/filepath"
	"testing"
)

func TestPiRetainsRawAutomationButSkipsItInDialogue(t *testing.T) {
	path := filepath.Join(t.TempDir(), "noise.jsonl")
	raw := `{"type":"session","id":"noise","cwd":"/repo"}
{"type":"custom_message","customType":"adeck-bootstrap","id":"boot","content":"runtime instructions"}
{"type":"message","id":"notify","parentId":"boot","message":{"role":"user","content":"[herdr-wake] agent \"job\" -> settled (status idle)"}}
{"type":"message","id":"question","parentId":"notify","message":{"role":"user","content":"Explain the [herdr-wake] marker."}}
`
	if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	s, err := importers.NewPiAdapter("").Parse(context.Background(), "", importers.DiscoveredItem{SourceKey: path})
	if err != nil {
		t.Fatal(err)
	}
	if string(s.RawBody) != raw || len(s.Turns) != 1 || s.Turns[0].Body != "Explain the [herdr-wake] marker." {
		t.Fatalf("want one real request with original source, got %d turns", len(s.Turns))
	}
}

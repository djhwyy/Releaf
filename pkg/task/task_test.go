package task

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAcceptanceChecksActualDeliverables(t *testing.T) {
	dir := t.TempDir()
	p := Policy{Command: []string{"sh", "-c", "printf '还缺原始证据'; exit 2"}}
	if err := os.WriteFile(filepath.Join(dir, "report"), []byte("正文"), 0600); err != nil {
		t.Fatal(err)
	}
	if c := p.Check(context.Background(), dir); c.Status != Blocked || !strings.Contains(c.Reason, "还缺原始证据") {
		t.Fatal(c)
	}
	p.Command = []string{"sh", "-c", "exit 1"}
	if c := p.Check(context.Background(), dir); c.Status != Repair {
		t.Fatal(c)
	}
	p.Command = []string{"sh", "-c", "test -s report"}
	if c := p.Check(context.Background(), dir); c.Status != Complete {
		t.Fatal(c)
	}
}

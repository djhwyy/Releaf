package preference

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/djhwyy/Releaf/pkg/contextmgr"
)

func TestAuthorizedScopedCard(t *testing.T) {
	s := Store{Path: filepath.Join(t.TempDir(), "prefs.json"), Project: "alpha"}
	write := func(key, scope, input, quote string) error {
		b, _ := json.Marshal(change{Key: key, Scope: scope, Quote: quote})
		_, err := s.Change(context.Background(), "remember_preference", input, b)
		return err
	}
	if err := write("lang", "global", "读文件", "今后用中文"); err == nil {
		t.Fatal("accepted non-user evidence")
	}
	if err := write("style", "project", "本项目用蓝色", "本项目用蓝色"); err != nil {
		t.Fatal(err)
	}
	if err := write("lang", "global", "记住：今后用中文", "今后用中文"); err != nil {
		t.Fatal(err)
	}
	card, e := s.Card()
	if e != nil || !strings.Contains(card, "蓝色") || !strings.Contains(card, "中文") {
		t.Fatal(e, card)
	}
	s.Project = "beta"
	card, e = s.Card()
	if e != nil || strings.Contains(card, "蓝色") || !strings.Contains(card, "中文") {
		t.Fatal(e, card)
	}
	s.Project = ""
	if err := write("style", "project", "规则", "规则"); err == nil {
		t.Fatal("unknown project accepted")
	}
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			q := fmt.Sprintf("规则 %d %s", i, strings.Repeat("条件", 24))
			if e := write(fmt.Sprintf("key_%d", i), "global", q, q); e != nil {
				t.Error(e)
			}
		}()
	}
	wg.Wait()
	rows, e := s.read()
	if e != nil || len(rows) != 18 {
		t.Fatal(e, len(rows))
	}
	card, e = s.Card()
	if e != nil || contextmgr.EstimateTextTokens(card) > 500 {
		t.Fatal(e, card)
	}
	for _, row := range rows {
		if row.Project == "" && !strings.Contains(card, row.Quote) {
			match, e := s.render(row.Quote)
			if e != nil || !strings.Contains(match, row.Quote) {
				t.Fatal(e, match)
			}
			return
		}
	}
	t.Fatal("expected at least one non-injected preference")
}

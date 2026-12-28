package facts

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestMem0ScopedSearch(t *testing.T) {
	t.Setenv("RELEAF_TEST_FACT_KEY", "test-only")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b struct {
			Query   string
			Filters map[string]string
		}
		if r.Method != "POST" || r.URL.Path != "/search" || r.Header.Get("X-API-Key") != "test-only" || json.NewDecoder(r.Body).Decode(&b) != nil || b.Query != "旧样例" || b.Filters["user_id"] != "alice" {
			t.Error("unexpected search request")
		}
		w.Write([]byte(`{"results":[{"id":"12","memory":"秋枫","user_id":"alice"},{"memory":"无关","user_id":"other"}]}`))
	}))
	defer srv.Close()
	hits, e := Mem0(srv.URL, "alice", "RELEAF_TEST_FACT_KEY")(context.Background(), "旧样例")
	if e != nil || len(hits) != 1 || hits[0] != (Hit{"mem0:alice:12", "秋枫"}) {
		t.Fatal(hits, e)
	}
}

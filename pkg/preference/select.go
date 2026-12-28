package preference

import (
	"encoding/json"
	"regexp"
	"sort"
	"strings"
	"unicode"

	"github.com/djhwyy/Releaf/pkg/contextmgr"
)

// Evidence contains user text, never model-generated retrieval labels.
type Evidence struct {
	Kind    string `json:"kind"`
	Key     string `json:"key"`
	Project string `json:"project,omitempty"`
	Quote   string `json:"quote"`
}
type Selection struct {
	Defaults, Candidates []Evidence
	Reason               string
}

// Exact metadata phrases, words and CJK bigrams. No network or embedding model.
var words = regexp.MustCompile(`[\p{Han}]+|[\p{L}\p{N}]+`)

func terms(s string) map[string]bool {
	t := map[string]bool{}
	for _, w := range words.FindAllString(strings.ToLower(s), -1) {
		rs := []rune(w)
		if len(rs) < 2 {
			continue
		}
		if unicode.Is(unicode.Han, rs[0]) {
			for i := 1; i < len(rs); i++ {
				t[string(rs[i-1:i+1])] = true
			}
		} else {
			t[w] = true
		}
	}
	return t
}
func (s *Store) Select(query string) (Selection, error) {
	// A facts-only installation has no preference records, but still uses the
	// historical-query cue to decide when to ask the retriever.
	var rs []record
	var e error
	if s != nil {
		rs, e = s.read()
	}
	if e != nil {
		return Selection{}, e
	}
	query = strings.ToLower(strings.TrimSpace(query))
	qt := terms(query)
	type hit struct {
		ev    Evidence
		score int
	}
	var hits []hit
	var plan Selection
	for i := len(rs) - 1; i >= 0; i-- {
		r := rs[i]
		if r.Project != "" && s.Project != r.Project {
			continue
		}
		ev := Evidence{"preference", r.Key, r.Project, r.Quote}
		if r.Applicability == "always" {
			plan.Defaults = append(plan.Defaults, ev)
			continue
		}
		score := 0
		if len([]rune(query)) >= 2 && strings.Contains(strings.ToLower(r.Key+" "+r.Quote), query) {
			score += 5
		}
		for _, v := range r.Triggers {
			if v != "" && strings.Contains(query, strings.ToLower(v)) {
				score += 12
			}
		}
		for w := range terms(r.Key + " " + r.Quote + " " + strings.Join(r.Triggers, " ")) {
			if qt[w] {
				score++
			}
		}
		if score >= 2 {
			hits = append(hits, hit{ev, score})
		}
	}
	sort.SliceStable(hits, func(i, j int) bool { return hits[i].score > hits[j].score })
	for _, h := range hits {
		plan.Candidates = append(plan.Candidates, h.ev)
	}
	if len(hits) > 3 {
		plan.Reason = "多个候选"
	} else if len(hits) > 1 && hits[0].score-hits[1].score <= 2 {
		plan.Reason = "候选相关度接近"
	}
	for _, cue := range []string{"以前", "上次", "之前", "过去", "我的习惯", "我的偏好", "以前的格式", "老规矩", "as usual", "last time", "my usual", "my preference"} {
		if strings.Contains(query, cue) && (len(hits) == 0 || hits[0].score < 12) {
			plan.Reason = "用户提及既有记忆但缺少强匹配"
			break
		}
	}
	return plan, nil
}

// Give both tiers space, then use the remaining budget without splitting records.
func CardFor(defaults, selected []Evidence) string {
	var lines []string
	seen := map[Evidence]bool{}
	add := func(es []Evidence, limit int) {
		for _, x := range es {
			if seen[x] {
				continue
			}
			b, _ := json.Marshal(x)
			next := append(lines, string(b))
			if contextmgr.EstimateTextTokens(strings.Join(next, "\n")) <= limit {
				lines = next
				seen[x] = true
			}
		}
	}
	add(defaults, 220)
	add(selected, 500)
	add(defaults, 500)
	return strings.Join(lines, "\n")
}

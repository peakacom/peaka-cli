package cli

import (
	"encoding/json"
	"testing"
)

func TestSemanticQuestionFromFlags(t *testing.T) {
	q := semanticQuestion{
		metrics:    []string{"subscribers"},
		dimensions: []string{"kpi.segment", "kpi.month:month"},
		filters:    []string{`kpi.region=["north","south"]`, "kpi.status=active"},
		segments:   []string{"kpi.fiber"},
		having:     []string{`subscribers={"op":"gt","value":10}`},
		sorts:      []string{"subscribers:DESC"},
		limit:      5,
		totals:     "GRAND",
		pivot:      "kpi.segment=a,b",
	}
	b, err := q.body("13", "abone", "kpi")
	if err != nil {
		t.Fatal(err)
	}
	got, _ := json.Marshal(b)
	want := `{"catalogId":"13","dimensions":["kpi.segment",{"field":"kpi.month","grain":"month"}],"explore":"kpi",` +
		`"filters":{"kpi.region":["north","south"],"kpi.status":"active"},"having":{"subscribers":{"op":"gt","value":10}},` +
		`"limit":5,"metrics":["subscribers"],"model":"abone","pivot":{"field":"kpi.segment","values":["a","b"]},` +
		`"segments":["kpi.fiber"],"sort":[{"direction":"desc","field":"subscribers"}],"totals":"grand"}`
	if string(got) != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
	if _, err := (&semanticQuestion{filters: []string{"no-equals"}}).body("1", "m", "e"); err == nil {
		t.Fatal("a filter without = is refused")
	}
}

func TestSemanticQuestionJSONFromTool(t *testing.T) {
	got := semanticQuestionJSON(map[string]any{
		"metrics":    []any{"revenue"},
		"dimensions": []any{"kpi.month:quarter"},
		"segments":   []any{"kpi.fiber"},
		"sort":       []any{"revenue:desc"},
		"limit":      float64(3),
		"catalog":    "ignored",
	})
	want := `{"dimensions":[{"field":"kpi.month","grain":"quarter"}],"limit":3,"metrics":["revenue"],"segments":["kpi.fiber"],"sort":[{"direction":"desc","field":"revenue"}]}`
	if got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
}

func TestRollupNote(t *testing.T) {
	if n := rollupNote(json.RawMessage(`{"used":"genel"}`)); n != "answered from rollup genel" {
		t.Fatal(n)
	}
	n := rollupNote(json.RawMessage(`{"used":null,"candidates":[{"rollup":"genel","reason":"DIMENSION_NOT_KEPT","detail":"kpi.city"}]}`))
	if n != "computed from the sources; genel: DIMENSION_NOT_KEPT (kpi.city)" {
		t.Fatal(n)
	}
	if rollupNote(nil) != "" {
		t.Fatal("no decision, no note")
	}
}

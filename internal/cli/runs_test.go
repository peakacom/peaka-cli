package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/peakacom/peaka-cli/internal/api"
)

const testNext = "https://partner.peaka.studio/api/v1/data/projects/P1/queries/executeAsync/20261201_093012_00042_x7k2p?page=eyJwIjoiZXhlYyJ9&format=COMPACT"

func sp(s string) *string { return &s }

func testPage(rows [][]*string, cols int, next string) *queryPage {
	p := &queryPage{QueryID: "20261201_093012_00042_x7k2p", Data: rows, NextURI: next}
	for i := 0; i < cols; i++ {
		p.Columns = append(p.Columns, struct {
			ColumnName string `json:"columnName"`
			DataType   string `json:"dataType"`
		}{fmt.Sprintf("c%d", i), "varchar"})
	}
	return p
}

func TestRunCursorIsTheHostedMCPs(t *testing.T) {
	c := runCursor(testNext)
	// The hosted MCP writes base64url of {"q":…,"p":…}: either reads the other's cursor.
	if c != "eyJwIjoiZXlKd0lqb2laWGhsWXlKOSIsInEiOiIyMDI2MTIwMV8wOTMwMTJfMDAwNDJfeDdrMnAifQ" {
		t.Fatalf("cursor %q", c)
	}
	q, p, err := parseRunCursor(c)
	if err != nil || q != "20261201_093012_00042_x7k2p" || p != "eyJwIjoiZXhlYyJ9" {
		t.Fatalf("parsed %q %q %v", q, p, err)
	}
	if _, _, err := parseRunCursor("not-a-cursor"); err == nil {
		t.Fatal("a stranger cursor was accepted")
	}
}

func TestAnswerKeepsWithinItsSize(t *testing.T) {
	l := runLimits{PageSize: 500, AnswerChars: defaultAnswerChars}
	long := strings.Repeat("x", maxCellChars+5)
	a := answerOf(testPage([][]*string{{sp(long), nil}}, 2, testNext), l)
	if *a.Rows[0][0] != strings.Repeat("x", maxCellChars)+"… (+5 characters)" || a.Rows[0][1] != nil || a.TruncatedCells != 1 || a.Cursor == "" {
		t.Fatalf("default size: %+v", a)
	}
	if !strings.Contains(a.Note, "More rows follow") {
		t.Fatalf("note %q", a.Note)
	}

	raised := answerOf(testPage([][]*string{{sp(long)}}, 1, ""), runLimits{PageSize: 500, AnswerChars: 200_000})
	if *raised.Rows[0][0] != long || raised.TruncatedCells != 0 {
		t.Fatal("a raised answer cut a value")
	}

	wide := make([]*string, 30)
	for i := range wide {
		wide[i] = sp(strings.Repeat("w", 1_990))
	}
	one := answerOf(testPage([][]*string{wide}, 30, testNext), l)
	b, _ := json.Marshal(one)
	if len(b) > defaultAnswerChars || one.ReturnedRows != 1 || one.Cursor == "" || one.CellsCutTo >= maxCellChars {
		t.Fatalf("single wide row: %d chars, %+v", len(b), one.CellsCutTo)
	}

	many := make([]*string, 2_000)
	for i := range many {
		many[i] = sp(strings.Repeat("w", 500))
	}
	over := answerOf(testPage([][]*string{many}, 2_000, testNext), l)
	if !over.TooLarge || over.ReturnedRows != 0 || over.Cursor == "" || !strings.Contains(over.Note, "select fewer columns") {
		t.Fatalf("row over the answer: %+v", over.Note)
	}

	running := answerOf(testPage(nil, 0, testNext), l)
	if !running.Running || !strings.Contains(running.Note, "still running") {
		t.Fatalf("running: %+v", running)
	}
}

func TestLimitsAndTheMCPServersSize(t *testing.T) {
	if q := (runLimits{PageSize: 500, AnswerChars: 40_000}).query("pg"); q.Get("maxBytes") != "32000" || q.Get("page") != "pg" || q.Get("format") != "COMPACT" {
		t.Fatalf("query %v", q)
	}
	if q := (runLimits{PageSize: 10}).query(""); q.Has("maxBytes") {
		t.Fatal("no size asked for, yet maxBytes sent")
	}
	t.Setenv(answerCharsEnv, "100000")
	l, err := (&runFlags{pageSize: 500, maxChars: 900_000}).limits()
	if err != nil || l.AnswerChars != 100_000 {
		t.Fatalf("a tool asked past its server's size: %+v %v", l, err)
	}
	l, _ = (&runFlags{pageSize: 500}).limits()
	if l.AnswerChars != 100_000 {
		t.Fatalf("a tool without maxChars did not get its server's size: %d", l.AnswerChars)
	}
	if _, err := (&runFlags{pageSize: 0}).limits(); err == nil {
		t.Fatal("page size 0 accepted")
	}
	if answerCharsFrom("5", 40_000) != 40_000 || answerCharsFrom("250000", 0) != 250_000 {
		t.Fatal("answer size setting")
	}
}

func TestWithinAnswer(t *testing.T) {
	small := &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "ok"}}}
	if withinAnswer("peaka_run", small, defaultAnswerChars) != small {
		t.Fatal("a small answer was changed")
	}
	big := &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: strings.Repeat("y", 50_000)}}}
	out := withinAnswer("peaka_run", big, defaultAnswerChars).Content[0].(*mcp.TextContent).Text
	var body map[string]any
	_ = json.Unmarshal([]byte(out), &body)
	if body["tooLarge"] != true || body["characters"].(float64) != 50_000 || !strings.Contains(body["note"].(string), "--max-answer-chars") {
		t.Fatalf("over the size: %s", out)
	}
	if withinAnswer("peaka_run", big, 100_000) != big {
		t.Fatal("a raised server cut an answer within its size")
	}
}

// Only a run's first page names its tables: a slow run, whose rows come on a later page, still says it read one live.
func TestASlowRunStillSaysATableWasReadLive(t *testing.T) {
	reads := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		reads++
		w.Header().Set("Content-Type", "application/json")
		if reads == 1 {
			fmt.Fprintf(w, `{"queryId":"r1","state":"RUNNING","data":[],"nextUri":%q}`, testNext)
			return
		}
		fmt.Fprint(w, `{"queryId":"r1","state":"FINISHED","columns":[{"columnName":"n","dataType":"bigint"}],"data":[["7"]]}`)
	}))
	defer srv.Close()
	first := testPage(nil, 0, testNext)
	first.Tables = []executedTable{{Table: "stripe.payment.charges", Cache: "live"}}
	l := runLimits{PageSize: 500, Wait: 30 * time.Second}
	page, err := untilRows(context.Background(), api.New(srv.URL, "test", 5*time.Second), "P1", first, l, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	a := answerOf(page, l)
	if reads != 2 || a.ReturnedRows != 1 || len(a.Tables) != 1 || !strings.Contains(a.Note, "stripe.payment.charges was read live") {
		t.Errorf("after %d reads: %+v", reads, a)
	}
}

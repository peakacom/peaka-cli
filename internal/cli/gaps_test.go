package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/spf13/cobra"

	"github.com/peakacom/peaka-cli/internal/api"
	"github.com/peakacom/peaka-cli/internal/config"
)

const governedNote = "An access rule applies to the rows you read from pg.public.patients: this result covers only the rows you may see."

// governedServer answers a run over two pages, both shaped by an access rule, and keeps what it was sent.
func governedServer(t *testing.T, sent *[]string) *httptest.Server {
	governed := `"governance":{"rowsLimited":["pg.public.patients"],"masked":[{"table":"pg.public.patients","column":"ssn","effect":"NULL"}],"note":"` + governedNote + `"}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		*sent = append(*sent, req.Method+" "+req.URL.RequestURI()+" "+req.Header.Get("Content-Type")+" "+string(body))
		w.Header().Set("Content-Type", "application/json")
		columns := `"columns":[{"columnName":"ssn","dataType":"varchar"}]`
		switch {
		case strings.HasSuffix(req.URL.Path, "/queries"):
			fmt.Fprint(w, `[{"id":"q1","displayName":"patients","queryType":"PLAIN"}]`)
		case strings.HasSuffix(req.URL.Path, "/executeAsync"):
			fmt.Fprint(w, `{"queryId":"r1","state":"RUNNING",`+columns+`,"data":[[null]],"nextUri":"http://x/api/v1/data/projects/p/queries/executeAsync/r1?page=2",`+governed+`}`)
		case strings.HasSuffix(req.URL.Path, "/executeAsync/r1"):
			fmt.Fprint(w, `{"queryId":"r1","state":"FINISHED",`+columns+`,"data":[[null]],`+governed+`}`)
		case strings.HasSuffix(req.URL.Path, "/semantic/query"):
			fmt.Fprint(w, `{"queryId":"r1","state":"FINISHED","statement":"SELECT 1",`+columns+`,"data":[[null]],`+governed+`}`)
		case strings.HasSuffix(req.URL.Path, "/model/convert"):
			w.Header().Set("Content-Type", "application/yaml")
			fmt.Fprint(w, "name: m\n")
		case strings.HasSuffix(req.URL.Path, "/ossie/export"):
			fmt.Fprint(w, `{"document":"ossie: 1\n","notes":["2 explores are kept for Peaka only"]}`)
		default:
			fmt.Fprint(w, `{"ok":true}`)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func runCommand(t *testing.T, srv *httptest.Server, format string, cmd *cobra.Command, args ...string) (stdout, stderr string) {
	t.Helper()
	previous := rt
	defer func() { rt, gf.format = previous, "" }()
	gf.format = format
	var out, errs strings.Builder
	rt = &Runtime{Ctx: context.Background(), Settings: &config.Settings{Project: "AbCdEf12", Format: format, Source: map[string]string{}},
		client: api.New(srv.URL, "test", 5*time.Second), Out: &out, Err: &errs}
	cmd.SetArgs(args)
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	if err := cmd.Execute(); err != nil {
		t.Fatalf("%v: %v", args, err)
	}
	return out.String(), errs.String()
}

// An answer an access rule shaped says so wherever its rows are read: without it a masked NULL reads as an empty value
// and a filtered total as the whole data (DEV-4250).
func TestAGovernedAnswerSaysSo(t *testing.T) {
	var sent []string
	srv := governedServer(t, &sent)

	for _, format := range []string{"json", "jsonl"} {
		for name, args := range map[string][]string{
			"runs":     {"start", "SELECT ssn FROM pg.public.patients"},
			"semantic": {"ask", "13", "m", "e", "-m", "patients"},
		} {
			cmd := newRunsCmd()
			if name == "semantic" {
				cmd = newSemanticCmd()
			}
			out, _ := runCommand(t, srv, format, cmd, args...)
			var a struct {
				Governance *queryGovernance `json:"governance"`
				Complete   *bool            `json:"complete"`
				Note       string           `json:"note"`
			}
			if err := json.Unmarshal([]byte(out), &a); err != nil {
				t.Fatalf("%s %s: %v: %s", name, format, err, out)
			}
			if a.Governance == nil || len(a.Governance.RowsLimited) != 1 || len(a.Governance.Masked) != 1 || a.Governance.Note != "" {
				t.Errorf("%s %s: governance: %s", name, format, out)
			}
			if !strings.HasPrefix(a.Note, governedNote) {
				t.Errorf("%s %s: the note says it first: %q", name, format, a.Note)
			}
			if a.Complete == nil || *a.Complete != (name == "semantic") {
				t.Errorf("%s %s: complete only without a next page: %s", name, format, out)
			}
		}
	}
	for _, format := range []string{"table", "json", "csv"} {
		out, said := runCommand(t, srv, format, newQueriesCmd(), "execute", "patients", "--max-rows", "0")
		if strings.Count(said, governedNote) != 1 || strings.Contains(out, governedNote) {
			t.Errorf("queries execute %s says it once, on stderr: %q %q", format, out, said)
		}
	}
	if _, said := runCommand(t, srv, "table", newRunsCmd(), "start", "SELECT 1"); !strings.Contains(said, governedNote) {
		t.Errorf("a table's note is on stderr: %q", said)
	}
}

func TestAnUngovernedAnswerIsAsBefore(t *testing.T) {
	a := answerOf(testPage([][]*string{{sp("1")}}, 1, ""), runLimits{PageSize: 500})
	if a.Governance != nil || a.Note != "" || !a.Complete {
		t.Errorf("nothing to say: %+v", a)
	}
	if n := governanceNote(&queryGovernance{Unavailable: true}); !strings.Contains(n, "could not be read") {
		t.Errorf("unknown is not nothing: %q", n)
	}
}

func TestTheAPIsNewFieldsAndRoutesHaveCommands(t *testing.T) {
	var sent []string
	srv := governedServer(t, &sent)
	doc := filepath.Join(t.TempDir(), "doc")
	if err := os.WriteFile(doc, []byte("view: orders {}"), 0o600); err != nil {
		t.Fatal(err)
	}
	last := func() string { return sent[len(sent)-1] }

	runCommand(t, srv, "json", newQueriesCmd(), "export", "patients", "--csv-bom")
	if !strings.Contains(last(), `"csvOptions":{"bom":true}`) {
		t.Errorf("bom: %s", last())
	}
	runCommand(t, srv, "json", newAPIKeysCmd(), "create", "--name", "ci", "--permissions", "view_project,execute_query")
	if !strings.Contains(last(), `"permissions":["view_project","execute_query"]`) {
		t.Errorf("permissions: %s", last())
	}
	runCommand(t, srv, "json", newAPIKeysCmd(), "create", "--name", "ci")
	if strings.Contains(last(), "permissions") {
		t.Errorf("permissions are sent only when named: %s", last())
	}
	runCommand(t, srv, "json", newSemanticCmd(), "lookml", "import", doc, "--name", "shop")
	if last() != "POST /data/projects/AbCdEf12/semantic/lookml/import?name=shop text/plain view: orders {}" {
		t.Errorf("lookml: %s", last())
	}
	runCommand(t, srv, "json", newSemanticCmd(), "model", "template")
	if !strings.HasPrefix(last(), "GET /data/projects/AbCdEf12/semantic/model-template ") {
		t.Errorf("template: %s", last())
	}
	if out, _ := runCommand(t, srv, "json", newSemanticCmd(), "model", "convert", doc); out != "name: m\n" ||
		!strings.HasPrefix(last(), "POST /data/projects/AbCdEf12/semantic/model/convert?format=yaml application/yaml ") {
		t.Errorf("convert: %q %s", out, last())
	}
	if out, said := runCommand(t, srv, "json", newSemanticCmd(), "ossie", "export", doc, "--model", "m"); out != "ossie: 1\n" ||
		!strings.Contains(said, "kept for Peaka only") || !strings.HasPrefix(last(), "POST /data/projects/AbCdEf12/semantic/ossie/export?model=m application/yaml ") {
		t.Errorf("ossie export: %q %q %s", out, said, last())
	}
}

// What a successful command says on stderr reaches the model as well: a model document's revision, which its save
// needs, and that an access rule shaped the rows. A run's answer carries its notes and stays one text.
func TestAToolAnswerKeepsTheNotes(t *testing.T) {
	texts := func(script string, notes bool) []string {
		res := runTool(context.Background(), "/bin/sh", []string{"-c", script}, "", 10*time.Second, false, defaultAnswerChars, notes)
		var out []string
		for _, c := range res.Content {
			out = append(out, c.(*mcp.TextContent).Text)
		}
		return out
	}
	if got := texts(`echo '{}'; echo 'revision: "e1"' >&2`, true); len(got) != 2 || got[0] != "{}" || got[1] != `revision: "e1"` {
		t.Errorf("both: %q", got)
	}
	if got := texts(`echo '{}'; echo note >&2`, false); len(got) != 1 {
		t.Errorf("a run's answer is one text: %q", got)
	}
	if got := texts(`echo Deleted. >&2`, true); len(got) != 1 || got[0] != "Deleted." {
		t.Errorf("only a note: %q", got)
	}
}

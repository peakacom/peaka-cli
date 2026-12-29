package cli

// Query runs answered a page at a time (CUS-79): the Partner API's Execute Query (async). A run starts with
// POST /data/projects/{p}/queries/executeAsync and every answer gives the next page's address; reading it never
// runs the query again (the pages are Trino's own), and a page is its starter's and its project's.
//
// The same answer, with the same limits and the same cursor, as the hosted MCP's query tools, so an agent that
// reads results through this CLI's MCP server sees what it would see there.

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/peakacom/peaka-cli/internal/api"
	"github.com/peakacom/peaka-cli/internal/output"
	"github.com/spf13/cobra"
)

const (
	// defaultAnswerChars is an MCP answer's size unless the server is started with --max-answer-chars.
	defaultAnswerChars = 40_000
	minAnswerChars     = 10_000
	maxAnswerChars     = 1_000_000
	// answerCharsEnv carries the MCP server's answer size to the commands its tools run.
	answerCharsEnv  = "PEAKA_MCP_MAX_ANSWER_CHARS"
	defaultRunRows  = 500
	maxRunRows      = 10_000
	maxCellChars    = 2_000
	minCellChars    = 50
	answerOverhead  = 8_000
	maxCallWaitSecs = 30
)

// queryPage is a page of Execute Query (async) in its COMPACT format.
type queryPage struct {
	QueryID string `json:"queryId"`
	State   string `json:"state"`
	Columns []struct {
		ColumnName string `json:"columnName"`
		DataType   string `json:"dataType"`
	} `json:"columns"`
	Data    [][]*string     `json:"data"`
	Tables  []executedTable `json:"tables"`
	NextURI string          `json:"nextUri"`
	// Governance is on every page of a run an access rule shaped for the caller; absent when none did (DEV-4250).
	Governance *queryGovernance `json:"governance"`
}

// queryGovernance says what access rules did to an answer: the tables whose rows were limited and the columns that
// read masked, by name only; never a rule or a value.
type queryGovernance struct {
	RowsLimited []string       `json:"rowsLimited,omitempty"`
	Masked      []maskedColumn `json:"masked,omitempty"`
	Unavailable bool           `json:"unavailable,omitempty"`
	Note        string         `json:"note,omitempty"`
}

type maskedColumn struct {
	Table  string `json:"table"`
	Column string `json:"column"`
	Effect string `json:"effect"`
}

// governanceNote is what a reader must know of an answer an access rule shaped, in the server's words: totals cover
// only the rows the caller may see, and a masked NULL is hidden, not empty.
func governanceNote(g *queryGovernance) string {
	switch {
	case g == nil:
		return ""
	case g.Note != "":
		return g.Note
	case g.Unavailable:
		return "Whether an access rule limited the rows or masked columns of this result could not be read."
	}
	return "An access rule limited the rows or masked columns of this result for you."
}

// runLimits are how large one answer may be: rows, characters (0: no limit), and how long to wait for first rows.
type runLimits struct {
	PageSize    int
	AnswerChars int
	Wait        time.Duration
}

// answerCharsFrom reads an answer size setting: a whole number from minAnswerChars to maxAnswerChars, else def.
func answerCharsFrom(raw string, def int) int {
	n, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || n < minAnswerChars || n > maxAnswerChars {
		return def
	}
	return n
}

// cellChars is how long a value may be: 2,000 characters within an answer of the default size, else uncut.
func (l runLimits) cellChars() int {
	if l.AnswerChars > 0 && l.AnswerChars <= defaultAnswerChars {
		return maxCellChars
	}
	return 0
}

func (l runLimits) query(page string) url.Values {
	q := url.Values{"format": {"COMPACT"}, "pageSize": {strconv.Itoa(l.PageSize)}}
	if l.AnswerChars > 0 {
		q.Set("maxBytes", strconv.Itoa(max(1_024, l.AnswerChars-answerOverhead)))
	}
	if page != "" {
		q.Set("page", page)
	}
	return q
}

// runCursor is the cursor of a nextUri: its run and page, as the hosted MCP writes it, so either reads the other's.
func runCursor(nextURI string) string {
	u, err := url.Parse(nextURI)
	if err != nil {
		return ""
	}
	page := u.Query().Get("page")
	parts := strings.Split(strings.TrimRight(u.Path, "/"), "/")
	queryID, _ := url.PathUnescape(parts[len(parts)-1])
	if page == "" || queryID == "" {
		return ""
	}
	b, _ := json.Marshal(map[string]string{"q": queryID, "p": page})
	return base64.RawURLEncoding.EncodeToString(b)
}

func parseRunCursor(cursor string) (queryID, page string, err error) {
	raw, decErr := base64.RawURLEncoding.DecodeString(strings.TrimRight(cursor, "="))
	var v struct{ Q, P string }
	if decErr != nil || json.Unmarshal(raw, &v) != nil || v.Q == "" || v.P == "" {
		return "", "", api.Exit(api.ExitUsage, "not a cursor of a query run: pass the cursor of the last answer as it is")
	}
	return v.Q, v.P, nil
}

// pagedUnsupported is the answer of a Peaka without Execute Query (async).
func pagedUnsupported(err error) error {
	var p *api.Problem
	if errors.As(err, &p) && p.Status == http.StatusNotFound && p.Code == "ROUTE_NOT_FOUND" {
		return api.Exit(api.ExitNotFound, "this Peaka does not answer queries a page at a time (Execute Query async): update it, or use `peaka sql`")
	}
	return err
}

func runPath(project string) string {
	return fmt.Sprintf("/data/projects/%s/queries/executeAsync", url.PathEscape(project))
}

func startRun(ctx context.Context, client *api.Client, project string, body map[string]any, l runLimits) (*queryPage, error) {
	q := l.query("")
	q.Set("maxWait", strconv.Itoa(waitSeconds(l.Wait)))
	var page queryPage
	if _, err := client.Do(ctx, http.MethodPost, runPath(project), q, body, &page); err != nil {
		return nil, pagedUnsupported(err)
	}
	return &page, nil
}

func readRun(ctx context.Context, client *api.Client, project, queryID, page string, l runLimits, wait time.Duration) (*queryPage, error) {
	q := l.query(page)
	q.Set("maxWait", strconv.Itoa(waitSeconds(wait)))
	var out queryPage
	if _, err := client.Do(ctx, http.MethodGet, runPath(project)+"/"+url.PathEscape(queryID), q, nil, &out); err != nil {
		return nil, pagedUnsupported(err)
	}
	return &out, nil
}

func cancelRun(ctx context.Context, client *api.Client, project, queryID, page string) error {
	_, err := client.Do(ctx, http.MethodDelete, runPath(project)+"/"+url.PathEscape(queryID), url.Values{"page": {page}}, nil, nil)
	return pagedUnsupported(err)
}

func waitSeconds(d time.Duration) int {
	return max(0, min(maxCallWaitSecs, int(d/time.Second)))
}

// untilRows follows a run that has no rows yet until it has some, ends, or the wait is over: then the answer is the
// run's cursor, read on with `peaka runs next`. Only the run's first page names the tables it reads and how, so they
// are kept for the page answered with: without them a slow live read would be taken for the whole table.
func untilRows(ctx context.Context, client *api.Client, project string, page *queryPage, l runLimits, started time.Time) (*queryPage, error) {
	for len(page.Data) == 0 && page.NextURI != "" {
		left := l.Wait - time.Since(started)
		if left < time.Second {
			return page, nil
		}
		queryID, p, err := parseRunCursor(runCursor(page.NextURI))
		if err != nil {
			return page, nil
		}
		tables := page.Tables
		if page, err = readRun(ctx, client, project, queryID, p, l, left); err != nil {
			return nil, err
		}
		if len(page.Tables) == 0 {
			page.Tables = tables
		}
	}
	return page, nil
}

// runAnswer is a page as the hosted MCP's query tools answer it.
type runAnswer struct {
	Columns        []map[string]any `json:"columns"`
	Rows           [][]*string      `json:"rows"`
	Tables         []executedTable  `json:"tables,omitempty"`
	Governance     *queryGovernance `json:"governance,omitempty"`
	ReturnedRows   int              `json:"returnedRows"`
	Complete       bool             `json:"complete"`
	Cursor         string           `json:"cursor,omitempty"`
	Running        bool             `json:"running,omitempty"`
	TruncatedCells int              `json:"truncatedCells,omitempty"`
	CellsCutTo     int              `json:"cellsCutTo,omitempty"`
	TooLarge       bool             `json:"tooLarge,omitempty"`
	Note           string           `json:"note,omitempty"`
}

// answerOf shapes a page within the answer size: values over 2,000 characters are cut on an answer of the default size,
// and a single row larger than the answer has its values cut shorter until it fits, keeping the cursor. Only a row
// that does not fit with every value at 50 characters is left out, said so with tooLarge.
func answerOf(page *queryPage, l runLimits) runAnswer {
	cursor := ""
	if page.NextURI != "" {
		cursor = runCursor(page.NextURI)
	}
	columns := make([]map[string]any, 0, len(page.Columns))
	for _, c := range page.Columns {
		var t any
		if c.DataType != "" {
			t = c.DataType
		}
		columns = append(columns, map[string]any{"name": c.ColumnName, "type": t})
	}
	var live, preparing []string
	for _, t := range page.Tables {
		switch t.Cache {
		case "live":
			live = append(live, t.Table)
		case "preparing":
			preparing = append(preparing, t.Table)
		}
	}
	build := func(cut int, tooLarge bool) runAnswer {
		rows := make([][]*string, 0, len(page.Data))
		truncated := 0
		if !tooLarge {
			for _, row := range page.Data {
				shown := make([]*string, len(row))
				for i, v := range row {
					if v != nil && cut > 0 && len([]rune(*v)) > cut {
						r := []rune(*v)
						s := fmt.Sprintf("%s… (+%d characters)", string(r[:cut]), len(r)-cut)
						shown[i] = &s
						truncated++
					} else {
						shown[i] = v
					}
				}
				rows = append(rows, shown)
			}
		}
		running := !tooLarge && len(rows) == 0 && cursor != ""
		var notes []string
		if n := governanceNote(page.Governance); n != "" {
			notes = append(notes, n)
		}
		if len(live) > 0 {
			verb := "was"
			if len(live) > 1 {
				verb = "were"
			}
			notes = append(notes, fmt.Sprintf("%s %s read live from a SaaS source, and a live read may return only the first page of records: do not present the result as complete.", strings.Join(live, ", "), verb))
		}
		if len(preparing) > 0 {
			notes = append(notes, fmt.Sprintf("The cache of %s has not finished its first sync, so it may be empty or partial.", strings.Join(preparing, ", ")))
		}
		switch {
		case tooLarge:
			n := fmt.Sprintf("A row of this page is over the %d characters an answer may have even with every value cut to %d characters, so this page's %d row(s) are not shown: select fewer columns.", l.AnswerChars, minCellChars, len(page.Data))
			if cursor != "" {
				n += " The cursor goes on after them."
			}
			notes = append(notes, n)
		case running:
			notes = append(notes, "The query is still running and has no rows yet: read on with the cursor.")
		case cursor != "":
			notes = append(notes, fmt.Sprintf("More rows follow. These %d rows are not the whole result: aggregate in SQL (COUNT, SUM, GROUP BY) for totals, or read the next page with the cursor. Pages are read in order and within 5 minutes of each other; the query is not run again.", len(rows)))
		}
		if truncated > 0 {
			n := fmt.Sprintf("%d long values are cut to %d characters", truncated, cut)
			if cut < maxCellChars {
				n += " so that the row fits the answer; select fewer columns to see more of them"
			}
			notes = append(notes, n+".")
		}
		a := runAnswer{Columns: columns, Rows: rows, Tables: page.Tables, Governance: page.Governance, ReturnedRows: len(rows), Complete: cursor == "", Cursor: cursor,
			Running: running, TooLarge: tooLarge, Note: strings.Join(notes, " ")}
		if truncated > 0 {
			a.TruncatedCells, a.CellsCutTo = truncated, cut
		}
		if a.Governance != nil { // its words are in the answer's note
			g := *a.Governance
			g.Note = ""
			a.Governance = &g
		}
		return a
	}
	fits := func(a runAnswer) bool {
		if l.AnswerChars <= 0 {
			return true
		}
		b, _ := json.Marshal(a)
		return len(b) <= l.AnswerChars
	}
	cut := l.cellChars()
	a := build(cut, false)
	if fits(a) {
		return a
	}
	longest := 0
	for _, row := range page.Data {
		for _, v := range row {
			if v != nil {
				longest = max(longest, len([]rune(*v)))
			}
		}
	}
	if cut == 0 || cut > longest {
		cut = longest
	}
	for cut > minCellChars {
		cut = max(minCellChars, cut/2)
		if a = build(cut, false); fits(a) {
			return a
		}
	}
	return build(cut, true)
}

// printRunAnswer writes an answer: whole in json or yaml, else its rows, with its notes and cursor on stderr.
func printRunAnswer(a runAnswer, page *queryPage) error {
	switch rt.Settings.Format {
	case "json", "yaml":
		return rt.print(a)
	case "jsonl":
		// One line, as the answer was measured: what the MCP server's query tools hand on.
		b, err := json.Marshal(a)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(rt.Out, string(b))
		return err
	}
	var columns, types []string
	for _, c := range page.Columns {
		columns = append(columns, c.ColumnName)
		types = append(types, c.DataType)
	}
	if len(columns) > 0 {
		gw, err := output.NewGridWriter(rt.Out, rt.Settings.Format, rt.outputOptions())
		if err != nil {
			return err
		}
		if err := gw.Begin(columns, types); err != nil {
			return err
		}
		for _, row := range a.Rows {
			vals := make([]any, len(row))
			for i, v := range row {
				if v != nil {
					t := ""
					if i < len(types) {
						t = types[i]
					}
					vals[i] = typedCell(t, *v)
				}
			}
			if err := gw.Row(vals); err != nil {
				return err
			}
		}
		if err := gw.End(); err != nil {
			return err
		}
	}
	if a.Note != "" {
		rt.note("%s", a.Note)
	}
	if a.Cursor != "" {
		rt.note("cursor: %s", a.Cursor)
	}
	return nil
}

type runFlags struct {
	pageSize, maxChars int
	wait               time.Duration
}

func (f *runFlags) add(cmd *cobra.Command) {
	cmd.Flags().IntVar(&f.pageSize, "page-size", defaultRunRows, fmt.Sprintf("rows on one answer, 1 to %d", maxRunRows))
	cmd.Flags().IntVar(&f.maxChars, "max-chars", 0, fmt.Sprintf("the largest answer in characters, %d to %d; values over %d characters are cut when it is %d or less (default: no limit, or the MCP server's)", minAnswerChars, maxAnswerChars, maxCellChars, defaultAnswerChars))
	cmd.Flags().DurationVar(&f.wait, "wait", 50*time.Second, "how long to wait for a run's first rows before answering with its cursor")
}

func (f *runFlags) limits() (runLimits, error) {
	if f.pageSize < 1 || f.pageSize > maxRunRows {
		return runLimits{}, api.Exit(api.ExitUsage, "--page-size must be 1 to %d", maxRunRows)
	}
	chars := f.maxChars
	if mcpChars := answerCharsFrom(os.Getenv(answerCharsEnv), 0); mcpChars > 0 && (chars == 0 || chars > mcpChars) {
		chars = mcpChars // an MCP tool asks for at most what its server's connection allows
	}
	if chars != 0 && (chars < minAnswerChars || chars > maxAnswerChars) {
		return runLimits{}, api.Exit(api.ExitUsage, "--max-chars must be %d to %d", minAnswerChars, maxAnswerChars)
	}
	return runLimits{PageSize: f.pageSize, AnswerChars: chars, Wait: f.wait}, nil
}

func newRunsCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "runs",
		Short: "Query runs answered a page at a time, read on with a cursor without running the query again",
		Long: `A run answers a statement or a saved query a page at a time. Each answer has the run's rows and, while more
follow, a cursor: pass it to "peaka runs next" for the next page. Pages come from the query engine's own paging,
so reading them never runs the query again; read them in order and within 5 minutes of each other. A page is
served only to the person who started the run, in its project.

  peaka runs start "SELECT id, status FROM stripe.payment.charges ORDER BY id" --page-size 1000
  peaka runs next <cursor>
  peaka runs start --query daily_revenue --format json
  peaka runs cancel <cursor>

For a terminal, "peaka sql" streams every row; "peaka runs" is for programs and agents that read a page at a time.`,
	}
	var startFlags, nextFlags runFlags
	var query string
	var timeout int
	start := &cobra.Command{
		Use:   "start [SQL]",
		Short: "Start a run of a statement or a saved query and print its first page",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			l, err := startFlags.limits()
			if err != nil {
				return err
			}
			body := map[string]any{}
			switch {
			case query != "" && len(args) == 0:
				p := map[string]string{}
				if err := resolveQuery(rt, query, p); err != nil {
					return err
				}
				body["id"] = p["query"]
			case query == "" && len(args) == 1 && strings.TrimSpace(args[0]) != "":
				body["statement"] = args[0]
			default:
				return api.Exit(api.ExitUsage, "give a SQL statement or --query, not both")
			}
			if timeout > 0 {
				body["timeout"] = timeout
			}
			project, err := rt.needProject()
			if err != nil {
				return err
			}
			client, err := rt.api()
			if err != nil {
				return err
			}
			started := time.Now()
			page, err := startRun(rt.Ctx, client, project, body, l)
			if err == nil {
				page, err = untilRows(rt.Ctx, client, project, page, l, started)
			}
			if err != nil {
				return err
			}
			return printRunAnswer(answerOf(page, l), page)
		},
	}
	start.Flags().StringVar(&query, "query", "", "run this saved query (id or name) instead of a statement")
	start.Flags().IntVar(&timeout, "query-timeout", 0, "server-side timeout in seconds")
	_ = start.RegisterFlagCompletionFunc("query", flagCompleter(completeQueries))
	startFlags.add(start)

	next := &cobra.Command{
		Use:   "next CURSOR",
		Short: "Print the next page of a run",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			l, err := nextFlags.limits()
			if err != nil {
				return err
			}
			queryID, p, err := parseRunCursor(args[0])
			if err != nil {
				return err
			}
			project, err := rt.needProject()
			if err != nil {
				return err
			}
			client, err := rt.api()
			if err != nil {
				return err
			}
			started := time.Now()
			page, err := readRun(rt.Ctx, client, project, queryID, p, l, l.Wait)
			if err == nil {
				page, err = untilRows(rt.Ctx, client, project, page, l, started)
			}
			if err != nil {
				return err
			}
			return printRunAnswer(answerOf(page, l), page)
		},
	}
	nextFlags.add(next)

	cancel := &cobra.Command{
		Use:   "cancel CURSOR",
		Short: "Stop a run before its end",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			queryID, p, err := parseRunCursor(args[0])
			if err != nil {
				return err
			}
			project, err := rt.needProject()
			if err != nil {
				return err
			}
			client, err := rt.api()
			if err != nil {
				return err
			}
			if err := cancelRun(rt.Ctx, client, project, queryID, p); err != nil {
				return err
			}
			rt.note("Cancelled.")
			return nil
		},
	}
	cmd.AddCommand(start, next, cancel)
	return cmd
}

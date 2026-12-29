package cli

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/spf13/cobra"

	"github.com/peakacom/peaka-cli/internal/api"
	"github.com/peakacom/peaka-cli/internal/build"
)

//go:embed sql-rules.md
var sqlRules string

// mcpTool maps one MCP tool onto a peaka command line. Every call runs the
// CLI as a subprocess with --format json --no-input, so the tool gets exactly
// what a script would: JSON on success, problem+json and an exit code on failure.
type mcpTool struct {
	Name        string
	Description string
	Params      []mcpParam
	Args        func(a map[string]any) []string
	Format      string // output format for the subprocess (default json)
	// Stdin, when set, is what the subprocess reads on stdin (a document given as "-").
	Stdin func(a map[string]any) string
}

type mcpParam struct {
	Name, Description, Type string // Type: string (default), integer, boolean, array
	Required                bool
}

func newMCPCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "mcp", Short: "Model Context Protocol server exposing the CLI to AI agents"}
	var timeout time.Duration
	var governanceWrites bool
	var answerChars int
	serve := &cobra.Command{
		Use:   "serve",
		Short: "Serve the CLI as MCP tools over stdio",
		Long: `Runs an MCP server on stdin/stdout. Each tool runs the corresponding peaka
command with the identity and context of this process (flags, environment,
configuration), so one server per configuration is the rule.

Claude Code:   claude mcp add peaka -- peaka mcp serve --project <id>
Claude Desktop / Cursor (mcpServers): {"peaka": {"command": "peaka", "args": ["mcp", "serve", "--project", "<id>"]}}

Tools: peaka_run (any command line), peaka_sql, and one tool per common
operation (list/describe/create for catalogs, tables, queries, caches,
metadata, connections, semantic catalogs). Resources: the agent guide and the
Trino SQL rule set.

peaka_sql and peaka_execute_query answer a page at a time (peaka runs), with a
cursor for peaka_read_query_page; the query is not run again for a page. Every
answer is kept within --max-answer-chars (40,000 by default); raise it for a
program that reads the answers itself, not a model.

Data governance is read-only through the server: tags, masking policies, row rules, the policy, groups, role grants
and member attributes can be read (and a tag suggested), not changed, unless the server is started with
--allow-governance-writes.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if answerChars < minAnswerChars || answerChars > maxAnswerChars {
				return api.Exit(api.ExitUsage, "--max-answer-chars must be %d to %d", minAnswerChars, maxAnswerChars)
			}
			return serveMCP(timeout, governanceWrites, answerChars)
		},
	}
	serve.Flags().DurationVar(&timeout, "tool-timeout", 5*time.Minute, "maximum run time of one tool call")
	serve.Flags().IntVar(&answerChars, "max-answer-chars", answerCharsFrom(os.Getenv(answerCharsEnv), defaultAnswerChars),
		fmt.Sprintf("the largest tool answer in characters, %d to %d (%s): raise it for a program that reads the answers itself, not a model", minAnswerChars, maxAnswerChars, answerCharsEnv))
	serve.Flags().BoolVar(&governanceWrites, "allow-governance-writes", false, "let tools change data governance, groups, role grants and member attributes")
	cmd.AddCommand(serve)
	return cmd
}

func serveMCP(timeout time.Duration, governanceWrites bool, answerChars int) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	server := mcp.NewServer(&mcp.Implementation{Name: "peaka", Version: build.Version}, nil)
	for _, t := range mcpTools() {
		t := t
		server.AddTool(&mcp.Tool{Name: t.Name, Description: t.Description, InputSchema: t.schema()}, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			var a map[string]any
			if len(req.Params.Arguments) > 0 {
				if err := json.Unmarshal(req.Params.Arguments, &a); err != nil {
					return toolError(fmt.Sprintf(`{"code":"USAGE","detail":"arguments are not a JSON object: %v"}`, err)), nil
				}
			}
			if a == nil {
				a = map[string]any{}
			}
			for _, p := range t.Params {
				if p.Required {
					if v, ok := a[p.Name]; !ok || v == nil || v == "" {
						return toolError(fmt.Sprintf(`{"code":"VALIDATION_FAILED","detail":"%s is required"}`, p.Name)), nil
					}
				}
			}
			args := t.Args(a)
			format := t.Format
			if format == "" {
				format = "json"
			}
			args = append(args, "--format", format, "--no-input")
			args = append(args, forwardedGlobals(a)...)
			stdin := ""
			if t.Stdin != nil {
				stdin = t.Stdin(a)
			}
			return withinAnswer(t.Name, runTool(ctx, exe, args, stdin, timeout, governanceWrites, answerChars, format != "jsonl"), answerChars), nil
		})
	}
	server.AddResource(&mcp.Resource{URI: "peaka://guide", Name: "peaka_agent_guide", MIMEType: "text/markdown",
		Description: "How to drive the peaka CLI as an agent: grammar, output contract, exit codes"},
		func(ctx context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
			return &mcp.ReadResourceResult{Contents: []*mcp.ResourceContents{{URI: "peaka://guide", MIMEType: "text/markdown", Text: agentGuide}}}, nil
		})
	server.AddResource(&mcp.Resource{URI: "peaka://sql-rules", Name: "peaka_sql_query_rule_set", MIMEType: "text/markdown",
		Description: "Rules for writing Trino SQL against Peaka: qualification, quoting, common mistakes to check before running a query"},
		func(ctx context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
			return &mcp.ReadResourceResult{Contents: []*mcp.ResourceContents{{URI: "peaka://sql-rules", MIMEType: "text/markdown", Text: sqlRules}}}, nil
		})
	return server.Run(context.Background(), &mcp.StdioTransport{})
}

// forwardedGlobals passes the server's own context flags (and a per-call projectId) to the subprocess.
func forwardedGlobals(a map[string]any) []string {
	var out []string
	add := func(flag, v string) {
		if v != "" {
			out = append(out, flag, v)
		}
	}
	add("--configuration", gf.configuration)
	add("--environment", gf.environment)
	add("--api-url", gf.apiURL)
	add("--dbc-url", gf.dbcURL)
	add("--account", gf.account)
	add("--org", gf.org)
	if p := str(a["projectId"]); p != "" {
		add("--project", p)
	} else {
		add("--project", gf.project)
	}
	return out
}

// runTool runs a command and answers with its output. With notes, what a successful command says on stderr follows as
// a text of its own (a model's revision, that an access rule limited the rows); a query run's answer (jsonl) carries
// its notes itself and is already measured to fit.
func runTool(ctx context.Context, exe string, args []string, stdin string, timeout time.Duration, governanceWrites bool, answerChars int, notes bool) *mcp.CallToolResult {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, args...)
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	cmd.Env = append(os.Environ(), fmt.Sprintf("%s=%d", answerCharsEnv, answerChars))
	if !governanceWrites {
		cmd.Env = append(cmd.Env, api.GuardEnv+"=governance")
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	if err != nil {
		code := -1
		if ee, ok := err.(*exec.ExitError); ok {
			code = ee.ExitCode()
		}
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = fmt.Sprintf(`{"code":"ERROR","detail":%q}`, err.Error())
		}
		return toolError(fmt.Sprintf("%s\n(exit %d)", msg, code))
	}
	text, said := strings.TrimSpace(stdout.String()), strings.TrimSpace(stderr.String())
	if text == "" {
		text, said = said, ""
		if text == "" {
			text = `{"ok":true}`
		}
	}
	content := []mcp.Content{&mcp.TextContent{Text: text}}
	if notes && said != "" {
		content = append(content, &mcp.TextContent{Text: said})
	}
	return &mcp.CallToolResult{Content: content}
}

func toolError(text string) *mcp.CallToolResult {
	return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: text}}}
}

func (t mcpTool) schema() *jsonschema.Schema {
	s := &jsonschema.Schema{Type: "object", Properties: map[string]*jsonschema.Schema{}}
	for _, p := range t.Params {
		typ := p.Type
		if typ == "" {
			typ = "string"
		}
		ps := &jsonschema.Schema{Type: typ, Description: p.Description}
		if typ == "array" {
			ps.Items = &jsonschema.Schema{Type: "string"}
		}
		s.Properties[p.Name] = ps
		if p.Required {
			s.Required = append(s.Required, p.Name)
		}
	}
	return s
}

// helpers for Args builders
func sarg(a map[string]any, k string) string { return str(a[k]) }
func opt(a map[string]any, k, flag string) []string {
	if v := str(a[k]); v != "" {
		return []string{flag, v}
	}
	return nil
}
func optBool(a map[string]any, k, flag string) []string {
	if b, _ := a[k].(bool); b {
		return []string{flag}
	}
	return nil
}
func cat(parts ...[]string) []string {
	var out []string
	for _, p := range parts {
		out = append(out, p...)
	}
	return out
}

var projectParam = mcpParam{Name: "projectId", Description: "Peaka project id; defaults to the server's project context"}

var (
	semCatalog  = mcpParam{Name: "catalog", Description: "semantic catalog id or name", Required: true}
	semModel    = mcpParam{Name: "model", Description: "model name", Required: true}
	semExplore  = mcpParam{Name: "explore", Description: "explore name", Required: true}
	semDocument = mcpParam{Name: "document", Description: "the document, as JSON or YAML text", Required: true}
	// semQuestionParams are a semantic question's parts, as peaka_semantic_query takes them.
	semQuestionParams = []mcpParam{
		{Name: "metrics", Description: "metric names", Type: "array"},
		{Name: "dimensions", Description: "dataset.field, or dataset.field:grain for a time grain", Type: "array"},
		{Name: "filters", Description: "row filters keyed by dataset.field: a value, a list, {op, value} or {or|and|not}", Type: "object"},
		{Name: "segments", Description: "named filters of the model, dataset.segment", Type: "array"},
		{Name: "having", Description: "filters on calculated metrics, keyed by metric", Type: "object"},
		{Name: "parameters", Description: "values for the model's parameters", Type: "object"},
		{Name: "sort", Description: "field or field:desc, fields the question asks for", Type: "array"},
		{Name: "limit", Description: "rows in all (default 1000)", Type: "integer"},
		{Name: "totals", Description: "none, rollup or grand"},
		{Name: "pivot", Description: "spread one dimension's values into columns: dataset.field or dataset.field=v1,v2"},
	}
)

// optArg is a positional argument when it is given.
func optArg(a map[string]any, k string) []string {
	if v := str(a[k]); v != "" {
		return []string{v}
	}
	return nil
}

// semanticQuestionJSON is a tool call's question parts as `peaka semantic ask --question` takes them.
func semanticQuestionJSON(a map[string]any) string {
	q := map[string]any{}
	for _, k := range []string{"metrics", "filters", "segments", "having", "parameters", "totals"} {
		if v, ok := a[k]; ok && v != nil && v != "" {
			q[k] = v
		}
	}
	if xs, ok := a["dimensions"].([]any); ok {
		var dims []any
		for _, x := range xs {
			d := str(x)
			if field, grain, cut := strings.Cut(d, ":"); cut {
				dims = append(dims, map[string]string{"field": field, "grain": grain})
			} else {
				dims = append(dims, d)
			}
		}
		q["dimensions"] = dims
	}
	if xs, ok := a["sort"].([]any); ok {
		var sort []map[string]string
		for _, x := range xs {
			field, dir, _ := strings.Cut(str(x), ":")
			entry := map[string]string{"field": field}
			if dir != "" {
				entry["direction"] = strings.ToLower(dir)
			}
			sort = append(sort, entry)
		}
		q["sort"] = sort
	}
	if v, ok := a["limit"].(float64); ok {
		q["limit"] = int(v)
	}
	if p := str(a["pivot"]); p != "" {
		field, values, _ := strings.Cut(p, "=")
		pivot := map[string]any{"field": field}
		if values != "" {
			pivot["values"] = strings.Split(values, ",")
		}
		q["pivot"] = pivot
	}
	b, _ := json.Marshal(q)
	return string(b)
}

func mcpTools() []mcpTool {
	tbl := mcpParam{Name: "table", Description: "catalog.schema.table (quote reserved words: peaka.\"table\".customers)", Required: true}
	catalog := mcpParam{Name: "catalog", Description: "catalog id or name", Required: true}
	query := mcpParam{Name: "query", Description: "saved query id or name", Required: true}
	cache := mcpParam{Name: "cache", Description: "cache id, or the cached table as catalog.schema.table", Required: true}
	return []mcpTool{
		{Name: "peaka_run", Description: "Run any peaka command line and return its output. Use peaka_help to discover commands and flags. Output is JSON; on failure the problem+json and exit code (2 usage, 3 identity, 4 not found, 5 permission, 6 invalid, 7 conflict, 8 failed, 9 retry, 10 waits for approval). Data governance, groups, role grants and member attributes are read-only unless the server was started with --allow-governance-writes.",
			Params: []mcpParam{{Name: "args", Description: "command arguments, e.g. [\"catalogs\",\"list\"] or [\"tables\",\"describe\",\"stripe.payment.charges\"]", Type: "array", Required: true}, projectParam},
			Args: func(a map[string]any) []string {
				var out []string
				if xs, ok := a["args"].([]any); ok {
					for _, x := range xs {
						out = append(out, str(x))
					}
				}
				return out
			}},
		{Name: "peaka_help", Description: "The peaka command tree (JSON) for one command or all of them; with no command, the short agent guide.",
			Params: []mcpParam{{Name: "command", Description: "command path, e.g. \"queries create\""}},
			Args: func(a map[string]any) []string {
				if c := sarg(a, "command"); c != "" {
					return append([]string{"help"}, strings.Fields(c)...)
				}
				return []string{"help", "--agent"}
			}, Format: "json"},
		{Name: "peaka_sql", Description: "Run a Trino SQL statement on the project (read the peaka://sql-rules resource first). Qualify tables as catalog.schema.table. The answer is { columns, rows, returnedRows } with up to pageSize rows (500 by default) that fit one answer; when more rows follow it has a cursor and a note: aggregate or narrow in SQL for totals, or read the next page with peaka_read_query_page and the cursor (the query is not run again). When it has governance, an access rule shaped it for you: rowsLimited means totals cover only the rows you may see, and a NULL in a masked column is hidden, not empty.",
			Params: append([]mcpParam{{Name: "statement", Description: "the SQL", Required: true}}, append(pageParams, projectParam)...),
			Args: func(a map[string]any) []string {
				return cat([]string{"runs", "start", sarg(a, "statement")}, pageArgs(a))
			}, Format: "jsonl"},
		{Name: "peaka_read_query_page", Description: "Read the next page of a query result: pass the cursor of the last answer of peaka_sql, peaka_execute_query or this tool. The answer has the same shape; the last page has no cursor. Pages are read in order and within 5 minutes of each other; an older cursor is gone (run the query again). The query is not run again for a page. Prefer aggregating in SQL to reading many pages.",
			Params: append([]mcpParam{{Name: "cursor", Description: "the cursor of the last answer", Required: true}}, append(pageParams, projectParam)...),
			Args: func(a map[string]any) []string {
				return cat([]string{"runs", "next", sarg(a, "cursor")}, pageArgs(a))
			}, Format: "jsonl"},
		{Name: "peaka_list_projects", Description: "List the projects of the organization in context (or --org).",
			Params: []mcpParam{{Name: "org", Description: "organization id or name"}},
			Args:   func(a map[string]any) []string { return cat([]string{"projects", "list"}, opt(a, "org", "--org")) }},
		{Name: "peaka_list_connections", Description: "List the project's connections.", Params: []mcpParam{projectParam},
			Args: func(a map[string]any) []string { return []string{"connections", "list"} }},
		{Name: "peaka_get_connection_detail", Description: "Detailed view of a connection: status, catalogs built on it.",
			Params: []mcpParam{{Name: "connection", Description: "connection id or name", Required: true}, projectParam},
			Args: func(a map[string]any) []string {
				return []string{"connections", "describe", sarg(a, "connection"), "--detail"}
			}},
		{Name: "peaka_list_catalogs", Description: "List the catalogs of the project.", Params: []mcpParam{projectParam},
			Args: func(a map[string]any) []string { return []string{"catalogs", "list"} }},
		{Name: "peaka_list_schemas", Description: "List the schemas of a catalog.", Params: []mcpParam{catalog, projectParam},
			Args: func(a map[string]any) []string { return []string{"schemas", "list", sarg(a, "catalog")} }},
		{Name: "peaka_list_tables", Description: "List the tables of catalog.schema.",
			Params: []mcpParam{{Name: "schema", Description: "catalog.schema", Required: true}, projectParam},
			Args:   func(a map[string]any) []string { return []string{"tables", "list", sarg(a, "schema")} }},
		{Name: "peaka_list_columns", Description: "Columns and types of a table.", Params: []mcpParam{tbl, projectParam},
			Args: func(a map[string]any) []string { return []string{"tables", "describe", sarg(a, "table")} }},
		{Name: "peaka_get_table_statistics", Description: "Row count and column statistics of a table.", Params: []mcpParam{tbl, projectParam},
			Args: func(a map[string]any) []string { return []string{"tables", "stats", sarg(a, "table")} }},
		{Name: "peaka_search", Description: "Find catalogs, schemas and tables whose name contains a term.",
			Params: []mcpParam{{Name: "term", Description: "search term", Required: true}, projectParam},
			Args:   func(a map[string]any) []string { return []string{"catalogs", "search", sarg(a, "term")} }},
		{Name: "peaka_list_queries", Description: "List saved queries.", Params: []mcpParam{projectParam},
			Args: func(a map[string]any) []string { return []string{"queries", "list"} }},
		{Name: "peaka_get_query", Description: "Show a saved query (SQL, type, schedule, path).", Params: []mcpParam{query, projectParam},
			Args: func(a map[string]any) []string { return []string{"queries", "describe", sarg(a, "query")} }},
		{Name: "peaka_create_query", Description: "Save a query as peaka.query.<name>; a MATERIALIZED query refreshes on a schedule.",
			Params: []mcpParam{{Name: "name", Description: "display name", Required: true}, {Name: "sql", Description: "the SQL", Required: true}, {Name: "path", Description: "folder path, e.g. /sales"}, {Name: "type", Description: "PLAIN (default) or MATERIALIZED"}, {Name: "every", Description: "ISO-8601 refresh interval for MATERIALIZED, e.g. PT6H"}, {Name: "cron", Description: "cron refresh schedule for MATERIALIZED"}, projectParam},
			Args: func(a map[string]any) []string {
				return cat([]string{"queries", "create", "--name", sarg(a, "name"), "--sql", sarg(a, "sql")}, opt(a, "path", "--path"), opt(a, "type", "--type"), opt(a, "every", "--every"), opt(a, "cron", "--cron"))
			}},
		{Name: "peaka_update_query", Description: "Change a saved query's name or SQL.",
			Params: []mcpParam{query, {Name: "name", Description: "new display name"}, {Name: "sql", Description: "new SQL"}, projectParam},
			Args: func(a map[string]any) []string {
				return cat([]string{"queries", "update", sarg(a, "query")}, opt(a, "name", "--name"), opt(a, "sql", "--sql"))
			}},
		{Name: "peaka_delete_query", Description: "Delete a saved query.", Params: []mcpParam{query, projectParam},
			Args: func(a map[string]any) []string { return []string{"queries", "delete", sarg(a, "query"), "--yes"} }},
		{Name: "peaka_execute_query", Description: "Run a saved query. The answer is { columns, rows, returnedRows } with up to pageSize rows (500 by default) that fit one answer; when more rows follow it has a cursor for peaka_read_query_page (the query is not run again). When it has governance, an access rule shaped it for you: rowsLimited means totals cover only the rows you may see, and a NULL in a masked column is hidden, not empty.",
			Params: append([]mcpParam{query}, append(pageParams, projectParam)...),
			Args: func(a map[string]any) []string {
				return cat([]string{"runs", "start", "--query", sarg(a, "query")}, pageArgs(a))
			}, Format: "jsonl"},
		{Name: "peaka_get_materialized_query_statuses", Description: "Refresh status of materialized queries (all, or one).",
			Params: []mcpParam{{Name: "query", Description: "saved query id or name (optional)"}, projectParam},
			Args: func(a map[string]any) []string {
				return cat([]string{"queries", "status"}, func() []string {
					if q := sarg(a, "query"); q != "" {
						return []string{q}
					}
					return nil
				}())
			}},
		{Name: "peaka_refresh_materialized_query", Description: "Refresh a materialized query now.", Params: []mcpParam{query, projectParam},
			Args: func(a map[string]any) []string { return []string{"queries", "refresh", sarg(a, "query")} }},
		{Name: "peaka_table_list", Description: "Start here for a data question: every table of the project on one line (description start, some columns, joins), grouped by catalog.schema in the `list` field. When status is too_large, narrow with catalog/schema or use peaka_search_relevant_tables.",
			Params: []mcpParam{{Name: "catalog", Description: "only this catalog (id or name)"}, {Name: "schema", Description: "only this schema"}, projectParam},
			Args: func(a map[string]any) []string {
				return cat([]string{"metadata", "table-list"}, opt(a, "catalog", "--catalog"), opt(a, "schema", "--schema"))
			}},
		{Name: "peaka_search_relevant_tables", Description: "The tables most likely to answer a question, ranked; use when peaka_table_list is too large.",
			Params: []mcpParam{{Name: "question", Description: "the question", Required: true}, {Name: "limit", Description: "number of tables, 1-10", Type: "integer"}, projectParam},
			Args: func(a map[string]any) []string {
				out := []string{"metadata", "relevant-tables", sarg(a, "question")}
				if v, ok := a["limit"].(float64); ok {
					out = append(out, "--limit", strconv.Itoa(int(v)))
				}
				return out
			}},
		{Name: "peaka_get_project_metadata", Description: "Metadata of the project's tables. To write SQL pass the chosen tables (from peaka_table_list) with format compact: columns, keys, relations, descriptions, short. Without tables and format: the full metadata, narrowed by catalog and schema.",
			Params: []mcpParam{
				{Name: "tables", Description: "catalog.schema.table names, up to 20", Type: "array"},
				{Name: "format", Description: "compact (short JSON) or ddl (CREATE TABLE text)"},
				{Name: "levels", Description: "with format: levels to include, e.g. catalogs,schemas,tables"},
				{Name: "samples", Description: "with format: include sample column values", Type: "boolean"},
				{Name: "catalog", Description: "catalog id or name"}, {Name: "schema", Description: "schema name"}, projectParam,
			},
			Args: func(a map[string]any) []string {
				out := cat([]string{"metadata", "describe"}, opt(a, "catalog", "--catalog"), opt(a, "schema", "--schema"),
					opt(a, "format", "--format-out"), opt(a, "levels", "--levels"), optBool(a, "samples", "--samples"))
				if xs, ok := a["tables"].([]any); ok {
					for _, x := range xs {
						out = append(out, "--table", str(x))
					}
				}
				return out
			}},
		{Name: "peaka_list_descriptions", Description: "Catalog and schema descriptions with their versions and whether they are editable here.",
			Params: []mcpParam{{Name: "catalog", Description: "only this catalog (id or name)"}, projectParam},
			Args: func(a map[string]any) []string {
				return cat([]string{"metadata", "descriptions", "list"}, opt(a, "catalog", "--catalog"))
			}},
		{Name: "peaka_refresh_project_metadata", Description: "Rebuild the AI metadata of the project or of one catalog (with catalog: waits for the job).",
			Params: []mcpParam{{Name: "catalog", Description: "catalog id or name"}, projectParam},
			Args: func(a map[string]any) []string {
				if c := sarg(a, "catalog"); c != "" {
					return []string{"metadata", "refresh", "--catalog", c, "--wait"}
				}
				return []string{"metadata", "refresh"}
			}},
		{Name: "peaka_get_metadata_refresh_status", Description: "Status of a catalog's metadata refresh job.", Params: []mcpParam{catalog, projectParam},
			Args: func(a map[string]any) []string { return []string{"metadata", "status", sarg(a, "catalog")} }},
		{Name: "peaka_get_relations", Description: "Relations between the tables of a catalog (for joins).", Params: []mcpParam{catalog, projectParam},
			Args: func(a map[string]any) []string { return []string{"metadata", "relations", "list", sarg(a, "catalog")} }},
		{Name: "peaka_query_golden_sqls", Description: "Golden SQL pairs similar to a question: known-good SQL to model on.",
			Params: []mcpParam{{Name: "question", Description: "the question", Required: true}, projectParam},
			Args: func(a map[string]any) []string {
				return []string{"metadata", "golden-sqls", "search", sarg(a, "question")}
			}},
		{Name: "peaka_semantic_search", Description: "Tables and columns relevant to a question, from the AI metadata.",
			Params: []mcpParam{{Name: "question", Description: "the question", Required: true}, projectParam},
			Args:   func(a map[string]any) []string { return []string{"metadata", "search", sarg(a, "question")} }},
		{Name: "peaka_list_semantic_models", Description: "Semantic models of the project: each semantic catalog, its models and their explores. Start here for a business question (metrics such as revenue or counts broken down by dimensions); then describe an explore and ask it with peaka_semantic_query.",
			Params: []mcpParam{{Name: "catalog", Description: "only this semantic catalog (id or name)"}, projectParam},
			Args: func(a map[string]any) []string {
				return cat([]string{"semantic", "models"}, optArg(a, "catalog"))
			}},
		{Name: "peaka_describe_semantic_explore", Description: "An explore's metrics, dimensions with their time grains, segments (named filters) and parameters, or the whole model's without explore. Use exactly these names in peaka_semantic_query.",
			Params: []mcpParam{semCatalog, semModel, {Name: "explore", Description: "the explore; without it the whole model"}, projectParam},
			Args: func(a map[string]any) []string {
				return cat([]string{"semantic", "describe", sarg(a, "catalog"), sarg(a, "model")}, optArg(a, "explore"))
			}},
		{Name: "peaka_list_semantic_questions", Description: "The models' saved questions, each as the SQL statement that asks it: a question the user's wording matches is the best start.",
			Params: []mcpParam{{Name: "catalog", Description: "only this semantic catalog"}, {Name: "model", Description: "only this model"}, projectParam},
			Args: func(a map[string]any) []string {
				return cat([]string{"semantic", "questions"}, opt(a, "catalog", "--catalog"), opt(a, "model", "--model"))
			}},
		{Name: "peaka_semantic_query", Description: "Ask an explore a question by naming its metrics, dimensions (dataset.field, or dataset.field:grain), filters ({field: value | [values] | {op, value}}), segments and having; Peaka writes the SQL from the model and runs it as you. The answer is { statement, reference, rollup, columns, rows, returnedRows } with a cursor for peaka_read_query_page while more rows follow; rollup.used names the rollup that answered (null: computed from the sources, same answer). A refusal names what the model offers instead.",
			Params: append(append([]mcpParam{semCatalog, semModel, semExplore}, semQuestionParams...), append(pageParams, projectParam)...),
			Args: func(a map[string]any) []string {
				return cat([]string{"semantic", "ask", sarg(a, "catalog"), sarg(a, "model"), sarg(a, "explore"), "--question", semanticQuestionJSON(a)}, pageArgs(a))
			}, Format: "jsonl"},
		{Name: "peaka_compile_semantic_query", Description: "The SQL statement a semantic question becomes and which rollup would answer it (rollup.used, or each candidate's reason), without running it.",
			Params: append([]mcpParam{semCatalog, semModel, semExplore}, append(semQuestionParams, projectParam)...),
			Args: func(a map[string]any) []string {
				return []string{"semantic", "compile", sarg(a, "catalog"), sarg(a, "model"), sarg(a, "explore"), "--question", semanticQuestionJSON(a)}
			}},
		{Name: "peaka_list_semantic_rollups", Description: "A semantic catalog's rollups (pre-aggregated tables): explore, dimensions, metrics, refresh schedule, and ready: whether questions they fit are answered from them now (notReadyReason when not).",
			Params: []mcpParam{semCatalog, projectParam},
			Args:   func(a map[string]any) []string { return []string{"semantic", "rollups", sarg(a, "catalog")} }},
		{Name: "peaka_get_semantic_model", Description: "The model document stored on a semantic catalog, to edit: as json (default) or yaml, or one model as an Apache Ossie document (as: ossie). The revision that follows the document is what peaka_save_semantic_model takes as ifMatch.",
			Params: []mcpParam{semCatalog, {Name: "as", Description: "json, yaml or ossie"}, {Name: "model", Description: "for ossie: the model when the catalog has several"}, projectParam},
			Args: func(a map[string]any) []string {
				return cat([]string{"semantic", "model", "get", sarg(a, "catalog")}, opt(a, "as", "--as"), opt(a, "model", "--model"))
			}},
		{Name: "peaka_validate_semantic_model", Description: "Check a model document (JSON or YAML text) against a semantic catalog; lists every problem, stores nothing. Validate every draft before saving.",
			Params: []mcpParam{semCatalog, semDocument, projectParam},
			Args: func(a map[string]any) []string {
				return []string{"semantic", "model", "validate", sarg(a, "catalog"), "-"}
			},
			Stdin: func(a map[string]any) string { return sarg(a, "document") }},
		{Name: "peaka_save_semantic_model", Description: "Replace a semantic catalog's model document (JSON or YAML text); validated first, effective at once for everyone. Validate first and save only after the user has seen what changes. Always pass ifMatch, the revision the document was read at, when changing a stored model: without it a change someone else saved in between is overwritten.",
			Params: []mcpParam{semCatalog, semDocument, {Name: "ifMatch", Description: "the revision peaka_get_semantic_model reported"}, projectParam},
			Args: func(a map[string]any) []string {
				return cat([]string{"semantic", "model", "save", sarg(a, "catalog"), "-"}, opt(a, "ifMatch", "--if-match"))
			},
			Stdin: func(a map[string]any) string { return sarg(a, "document") }},
		{Name: "peaka_import_semantic_ossie", Description: "Read an Apache Ossie document (YAML or JSON text) into a draft Peaka model; nothing is stored. Read untranslated and problems, then validate and save the draft.",
			Params: []mcpParam{semDocument, {Name: "name", Description: "model name when the document has none"}, {Name: "catalog", Description: "catalog for two-part sources"}, projectParam},
			Args: func(a map[string]any) []string {
				return cat([]string{"semantic", "ossie", "import", "-"}, opt(a, "name", "--name"), opt(a, "catalog", "--catalog"))
			},
			Stdin: func(a map[string]any) string { return sarg(a, "document") }},
		{Name: "peaka_get_cache_statuses", Description: "Caches of the project with their status.",
			Params: []mcpParam{{Name: "catalog", Description: "only this catalog"}, {Name: "schema", Description: "only this catalog.schema"}, projectParam},
			Args: func(a map[string]any) []string {
				return cat([]string{"cache", "list"}, opt(a, "catalog", "--catalog"), opt(a, "schema", "--schema"))
			}},
		{Name: "peaka_create_cache", Description: "Cache a table in Peaka, optionally on a schedule (cron-like expressions).",
			Params: []mcpParam{tbl, {Name: "fullRefresh", Description: "full refresh schedule"}, {Name: "incremental", Description: "incremental update schedule"}, projectParam},
			Args: func(a map[string]any) []string {
				return cat([]string{"cache", "create", "--table", sarg(a, "table")}, opt(a, "fullRefresh", "--full-refresh"), opt(a, "incremental", "--incremental"))
			}},
		{Name: "peaka_update_cache", Description: "Change a cache's schedules.",
			Params: []mcpParam{cache, {Name: "fullRefresh", Description: "full refresh schedule (empty removes)"}, {Name: "incremental", Description: "incremental schedule (empty removes)"}, projectParam},
			Args: func(a map[string]any) []string {
				return cat([]string{"cache", "update", sarg(a, "cache")}, opt(a, "fullRefresh", "--full-refresh"), opt(a, "incremental", "--incremental"))
			}},
		{Name: "peaka_delete_cache", Description: "Delete a cache.", Params: []mcpParam{cache, projectParam},
			Args: func(a map[string]any) []string { return []string{"cache", "delete", sarg(a, "cache"), "--yes"} }},
		{Name: "peaka_refresh_cache_full", Description: "Run a full refresh of a cache now.", Params: []mcpParam{cache, projectParam},
			Args: func(a map[string]any) []string { return []string{"cache", "refresh", sarg(a, "cache")} }},
		{Name: "peaka_refresh_cache_incremental", Description: "Run an incremental update of a cache now.", Params: []mcpParam{cache, projectParam},
			Args: func(a map[string]any) []string {
				return []string{"cache", "refresh", sarg(a, "cache"), "--incremental"}
			}},
		{Name: "peaka_create_semantic_catalog", Description: "Create a semantic catalog.",
			Params: []mcpParam{{Name: "name", Description: "catalog name", Required: true}, projectParam},
			Args:   func(a map[string]any) []string { return []string{"semantic-catalogs", "create", sarg(a, "name")} }},
		{Name: "peaka_create_semantic_table", Description: "Add a table fed by a saved query to a semantic catalog.",
			Params: []mcpParam{catalog, {Name: "schema", Description: "schema name", Required: true}, {Name: "table", Description: "table name", Required: true}, query, projectParam},
			Args: func(a map[string]any) []string {
				return []string{"semantic-catalogs", "add-table", sarg(a, "catalog"), "--schema", sarg(a, "schema"), "--table", sarg(a, "table"), "--query", sarg(a, "query")}
			}},
		{Name: "peaka_delete_semantic_table", Description: "Remove a semantic table.",
			Params: []mcpParam{catalog, {Name: "tableId", Description: "semantic table id", Required: true}, projectParam},
			Args: func(a map[string]any) []string {
				return []string{"semantic-catalogs", "remove-table", sarg(a, "catalog"), sarg(a, "tableId"), "--yes"}
			}},
		{Name: "peaka_list_exports", Description: "Exports of the project (files produced from tables or queries).", Params: []mcpParam{projectParam},
			Args: func(a map[string]any) []string { return []string{"exports", "list"} }},
		{Name: "peaka_export_query", Description: "Export a saved query's result to files and wait; the answer carries presigned download URLs.",
			Params: []mcpParam{query, {Name: "format", Description: "CSV (default), JSON, JSONL or PARQUET"}, projectParam},
			Args: func(a map[string]any) []string {
				return cat([]string{"queries", "export", sarg(a, "query"), "--wait"}, opt(a, "format", "--format-out"))
			}},
	}
}

// pageParams are the query tools' page parameters (CUS-79), as the hosted MCP's.
var pageParams = []mcpParam{
	{Name: "pageSize", Description: fmt.Sprintf("rows on one answer, 1 to %d (default %d); fewer come when they would pass maxChars", maxRunRows, defaultRunRows), Type: "integer"},
	{Name: "maxChars", Description: "the largest answer in characters, held to this server's --max-answer-chars (40,000 unless raised)", Type: "integer"},
}

func pageArgs(a map[string]any) []string {
	var out []string
	if v, ok := a["pageSize"].(float64); ok {
		out = append(out, "--page-size", strconv.Itoa(int(v)))
	}
	if v, ok := a["maxChars"].(float64); ok {
		out = append(out, "--max-chars", strconv.Itoa(int(v)))
	}
	return out
}

// withinAnswer keeps a tool's answer within the server's answer size (CUS-79): a larger one becomes a short answer
// saying how large it was and how to narrow it, as the hosted MCP does. The query tools keep themselves within it.
func withinAnswer(tool string, res *mcp.CallToolResult, answerChars int) *mcp.CallToolResult {
	size := 0
	for _, c := range res.Content {
		if t, ok := c.(*mcp.TextContent); ok {
			size += len(t.Text)
		}
	}
	if size <= answerChars {
		return res
	}
	note := fmt.Sprintf("The answer of %s is %d characters, over the %d a tool answer may have on this server, so it is not shown. Ask for a narrower scope (one catalog or schema, the tables you need, fewer fields with --fields).", tool, size, answerChars)
	if answerChars < maxAnswerChars {
		note += " A program reading the answers itself can raise the limit with --max-answer-chars on peaka mcp serve."
	}
	b, _ := json.Marshal(map[string]any{"tooLarge": true, "characters": size, "budget": answerChars, "note": note})
	return &mcp.CallToolResult{IsError: res.IsError, Content: []mcp.Content{&mcp.TextContent{Text: string(b)}}}
}

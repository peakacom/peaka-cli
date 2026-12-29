package cli

// Semantic models (DEV-4250): ask an explore by naming metrics, dimensions, filters and segments, see which rollup
// answers, and read, check and save the model document. The Partner API's semantic routes, as the hosted MCP's
// semantic tools use them.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/peakacom/peaka-cli/internal/api"
)

func semanticPath(project, rest string) string {
	return fmt.Sprintf("/data/projects/%s/semantic%s", url.PathEscape(project), rest)
}

// semanticCatalog resolves a semantic catalog's id or name to its id.
func semanticCatalog(ref string) (string, error) {
	if ref == "" {
		return "", api.Exit(api.ExitUsage, "name the semantic catalog")
	}
	if _, err := strconv.ParseInt(ref, 10, 64); err == nil {
		return ref, nil
	}
	params := map[string]string{}
	if err := resolveOneCatalog(rt, ref, params); err != nil {
		return "", err
	}
	return params["catalog"], nil
}

// semanticQuestion is the flags a question is given with, as the API's question.
type semanticQuestion struct {
	metrics, dimensions, filters, segments, having, sorts, params []string
	limit                                                         int
	totals, pivot, question                                       string
}

func (q *semanticQuestion) bind(cmd *cobra.Command) {
	f := cmd.Flags()
	f.StringArrayVarP(&q.metrics, "metric", "m", nil, "a metric, by name (repeatable)")
	f.StringArrayVarP(&q.dimensions, "dimension", "d", nil, "a dimension as dataset.field, or dataset.field:grain for a time grain (repeatable)")
	f.StringArrayVarP(&q.filters, "filter", "f", nil, `a row filter field=value; the value may be JSON: 'orders.status=["paid","sent"]', 'orders.amount={"op":"gte","value":100}' (repeatable)`)
	f.StringArrayVar(&q.segments, "segment", nil, "a named filter of the model, dataset.segment (repeatable)")
	f.StringArrayVar(&q.having, "having", nil, "a filter on a calculated metric, metric=value as --filter (repeatable)")
	f.StringArrayVar(&q.sorts, "sort", nil, "order by a dimension or metric asked for: field or field:desc (repeatable)")
	f.StringArrayVar(&q.params, "param", nil, "a model parameter, name=value (repeatable)")
	f.IntVar(&q.limit, "limit", 0, "rows in all (default 1000)")
	f.StringVar(&q.totals, "totals", "", "none, rollup or grand")
	f.StringVar(&q.pivot, "pivot", "", "spread one dimension's values into columns: dataset.field or dataset.field=v1,v2")
	f.StringVar(&q.question, "question", "", "the whole question as JSON instead of the flags (@file or - for a file or stdin)")
}

// jsonOrText reads a flag value as JSON when it is JSON, else as the text it is.
func jsonOrText(v string) any {
	var out any
	if err := json.Unmarshal([]byte(v), &out); err == nil {
		return out
	}
	return v
}

func keyed(flag string, items []string) (map[string]any, error) {
	if len(items) == 0 {
		return nil, nil
	}
	out := map[string]any{}
	for _, item := range items {
		k, v, ok := strings.Cut(item, "=")
		if !ok || strings.TrimSpace(k) == "" {
			return nil, api.Exit(api.ExitUsage, "--%s takes name=value, not %q", flag, item)
		}
		out[strings.TrimSpace(k)] = jsonOrText(v)
	}
	return out, nil
}

// body is the API question for catalog, model and explore.
func (q *semanticQuestion) body(catalogID, model, explore string) (map[string]any, error) {
	if q.question != "" {
		raw := []byte(q.question)
		if q.question == "-" || strings.HasPrefix(q.question, "@") {
			var err error
			if raw, err = readInput(strings.TrimPrefix(q.question, "@")); err != nil {
				return nil, err
			}
		}
		var b map[string]any
		if err := json.Unmarshal(raw, &b); err != nil {
			return nil, api.Exit(api.ExitUsage, "--question is not a JSON object: %v", err)
		}
		b["catalogId"], b["model"], b["explore"] = catalogID, model, explore
		return b, nil
	}
	b := map[string]any{"catalogId": catalogID, "model": model, "explore": explore}
	if len(q.metrics) > 0 {
		b["metrics"] = q.metrics
	}
	if len(q.dimensions) > 0 {
		var dims []any
		for _, d := range q.dimensions {
			if field, grain, ok := strings.Cut(d, ":"); ok {
				dims = append(dims, map[string]string{"field": field, "grain": grain})
			} else {
				dims = append(dims, d)
			}
		}
		b["dimensions"] = dims
	}
	if len(q.segments) > 0 {
		b["segments"] = q.segments
	}
	for flag, items := range map[string][]string{"filter": q.filters, "having": q.having, "param": q.params} {
		m, err := keyed(flag, items)
		if err != nil {
			return nil, err
		}
		if m != nil {
			b[map[string]string{"filter": "filters", "having": "having", "param": "parameters"}[flag]] = m
		}
	}
	if len(q.sorts) > 0 {
		var sort []map[string]string
		for _, s := range q.sorts {
			field, dir, _ := strings.Cut(s, ":")
			entry := map[string]string{"field": field}
			if dir != "" {
				entry["direction"] = strings.ToLower(dir)
			}
			sort = append(sort, entry)
		}
		b["sort"] = sort
	}
	if q.limit > 0 {
		b["limit"] = q.limit
	}
	if q.totals != "" {
		b["totals"] = strings.ToLower(q.totals)
	}
	if q.pivot != "" {
		field, values, _ := strings.Cut(q.pivot, "=")
		p := map[string]any{"field": field}
		if values != "" {
			p["values"] = strings.Split(values, ",")
		}
		b["pivot"] = p
	}
	return b, nil
}

// semanticPage is the first page of a semantic question: a run's page with the statement it was asked as.
type semanticPage struct {
	queryPage
	Statement string          `json:"statement"`
	Reference string          `json:"reference"`
	Rollup    json.RawMessage `json:"rollup"`
}

// semanticAnswer is a run's answer with the question's statement and rollup decision.
type semanticAnswer struct {
	Statement string          `json:"statement,omitempty"`
	Reference string          `json:"reference,omitempty"`
	Rollup    json.RawMessage `json:"rollup,omitempty"`
	runAnswer
}

// rollupNote says in a line which rollup answered, for a terminal.
func rollupNote(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var d struct {
		Used       *string `json:"used"`
		Candidates []struct {
			Rollup, Reason string
			Detail         *string
		} `json:"candidates"`
	}
	if json.Unmarshal(raw, &d) != nil {
		return ""
	}
	if d.Used != nil && *d.Used != "" {
		return "answered from rollup " + *d.Used
	}
	var why []string
	for _, c := range d.Candidates {
		w := c.Rollup + ": " + c.Reason
		if c.Detail != nil && *c.Detail != "" {
			w += " (" + *c.Detail + ")"
		}
		why = append(why, w)
	}
	if len(why) == 0 {
		return ""
	}
	return "computed from the sources; " + strings.Join(why, ", ")
}

func newSemanticCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:     "semantic",
		Aliases: []string{"sem"},
		Short:   "Semantic models: ask explores by metrics and dimensions, see rollups, read and save models",
		Long: `A semantic model publishes explores: governed metrics (already aggregated) and dimensions over the
project's tables. Ask one by naming its parts and Peaka writes the SQL from the model, runs it as you (masks and
row rules apply) and says whether a rollup (a pre-aggregated table) answered.

  peaka semantic models
  peaka semantic describe telco telco subscriber_kpi
  peaka semantic ask telco telco subscriber_kpi -m subscribers -d kpi.month:month --segment kpi.fiber --sort kpi.month__month
  peaka semantic compile telco telco subscriber_kpi -m revenue -d kpi.segment
  peaka semantic rollups telco
  peaka semantic model get telco --as yaml > telco.yaml
  peaka semantic model validate telco telco.yaml
  peaka semantic model save telco telco.yaml --if-match <etag>

CATALOG is the semantic catalog's id or name; MODEL and EXPLORE are names from "peaka semantic models".`,
	}

	models := &cobra.Command{
		Use:   "models [CATALOG]",
		Short: "The project's semantic catalogs, their models and explores",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			project, client, err := projectClient()
			if err != nil {
				return err
			}
			q := url.Values{}
			if len(args) == 1 {
				id, err := semanticCatalog(args[0])
				if err != nil {
					return err
				}
				q.Set("catalogId", id)
			}
			var out any
			if err := client.Get(rt.Ctx, semanticPath(project, "/models"), q, &out); err != nil {
				return err
			}
			return rt.print(out)
		},
	}

	describe := &cobra.Command{
		Use:   "describe CATALOG MODEL [EXPLORE]",
		Short: "An explore's metrics, dimensions with their grains, segments and parameters (or the whole model's)",
		Args:  cobra.RangeArgs(2, 3),
		RunE: func(cmd *cobra.Command, args []string) error {
			project, client, err := projectClient()
			if err != nil {
				return err
			}
			id, err := semanticCatalog(args[0])
			if err != nil {
				return err
			}
			path := semanticPath(project, "/catalogs/"+url.PathEscape(id)+"/models/"+url.PathEscape(args[1]))
			if len(args) == 3 {
				path += "/explores/" + url.PathEscape(args[2])
			}
			var out any
			if err := client.Get(rt.Ctx, path, nil, &out); err != nil {
				return err
			}
			return rt.print(out)
		},
	}

	var qCatalog, qModel string
	questions := &cobra.Command{
		Use:   "questions",
		Short: "The models' saved questions, each with the statement that asks it",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			project, client, err := projectClient()
			if err != nil {
				return err
			}
			q := url.Values{}
			if qCatalog != "" {
				id, err := semanticCatalog(qCatalog)
				if err != nil {
					return err
				}
				q.Set("catalogId", id)
			}
			if qModel != "" {
				q.Set("model", qModel)
			}
			var out any
			if err := client.Get(rt.Ctx, semanticPath(project, "/questions"), q, &out); err != nil {
				return err
			}
			return rt.print(out)
		},
	}
	questions.Flags().StringVar(&qCatalog, "catalog", "", "only this semantic catalog")
	questions.Flags().StringVar(&qModel, "model", "", "only this model")

	var askQ semanticQuestion
	var askPage runFlags
	ask := &cobra.Command{
		Use:   "ask CATALOG MODEL EXPLORE",
		Short: "Ask an explore a question by naming metrics, dimensions, filters and segments; prints its first page",
		Long: `Asks one explore a question and prints the first page of its rows; while more follow, a cursor for
"peaka runs next" (the question is not run again). The statement it was asked as and which rollup answered are
in the json answer, and on stderr for a terminal. A question the model cannot answer is refused before anything
runs, with a code and what the model offers instead.`,
		Args: cobra.ExactArgs(3),
		RunE: func(cmd *cobra.Command, args []string) error {
			l, err := askPage.limits()
			if err != nil {
				return err
			}
			project, client, err := projectClient()
			if err != nil {
				return err
			}
			id, err := semanticCatalog(args[0])
			if err != nil {
				return err
			}
			body, err := askQ.body(id, args[1], args[2])
			if err != nil {
				return err
			}
			q := l.query("")
			q.Set("maxWait", strconv.Itoa(waitSeconds(l.Wait)))
			started := time.Now()
			var first semanticPage
			if _, err := client.Do(rt.Ctx, http.MethodPost, semanticPath(project, "/query"), q, body, &first); err != nil {
				return err
			}
			page, err := untilRows(rt.Ctx, client, project, &first.queryPage, l, started)
			if err != nil {
				return err
			}
			a := semanticAnswer{Statement: first.Statement, Reference: first.Reference, Rollup: first.Rollup, runAnswer: answerOf(page, l)}
			switch rt.Settings.Format {
			case "json", "yaml":
				return rt.print(a)
			case "jsonl":
				b, err := json.Marshal(a)
				if err != nil {
					return err
				}
				_, err = fmt.Fprintln(rt.Out, string(b))
				return err
			}
			if note := rollupNote(first.Rollup); note != "" {
				rt.note("%s", note)
			}
			return printRunAnswer(a.runAnswer, page)
		},
	}
	askQ.bind(ask)
	askPage.add(ask)

	var compileQ semanticQuestion
	compile := &cobra.Command{
		Use:   "compile CATALOG MODEL EXPLORE",
		Short: "The statement a question becomes and which rollup would answer it, without running it",
		Args:  cobra.ExactArgs(3),
		RunE: func(cmd *cobra.Command, args []string) error {
			project, client, err := projectClient()
			if err != nil {
				return err
			}
			id, err := semanticCatalog(args[0])
			if err != nil {
				return err
			}
			body, err := compileQ.body(id, args[1], args[2])
			if err != nil {
				return err
			}
			var out any
			if _, err := client.Do(rt.Ctx, http.MethodPost, semanticPath(project, "/query/compile"), nil, body, &out); err != nil {
				return err
			}
			return rt.print(out)
		},
	}
	compileQ.bind(compile)

	rollups := &cobra.Command{
		Use:   "rollups CATALOG",
		Short: "A model's rollups and whether questions they fit are answered from them now",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			project, client, err := projectClient()
			if err != nil {
				return err
			}
			id, err := semanticCatalog(args[0])
			if err != nil {
				return err
			}
			var out struct {
				Catalog string           `json:"catalog"`
				Rollups []map[string]any `json:"rollups"`
			}
			if err := client.Get(rt.Ctx, semanticPath(project, "/catalogs/"+url.PathEscape(id)+"/rollups"), nil, &out); err != nil {
				return err
			}
			if len(out.Rollups) == 0 {
				rt.note("No rollups in %s.", out.Catalog)
			}
			return rt.print(out.Rollups)
		},
	}

	cmd.AddCommand(models, describe, questions, ask, compile, rollups, newSemanticModelCmd(), newSemanticOssieCmd(), newSemanticLookmlCmd())
	return cmd
}

// projectClient is the project and an API client, for commands that need both.
func projectClient() (string, *api.Client, error) {
	project, err := rt.needProject()
	if err != nil {
		return "", nil, err
	}
	client, err := rt.api()
	if err != nil {
		return "", nil, err
	}
	return project, client, nil
}

// documentBody is a model document read from a file or stdin, sent as YAML unless it is JSON.
func documentBody(name string, header http.Header) (*api.RawBody, error) {
	data, err := readInput(name)
	if err != nil {
		return nil, err
	}
	contentType := "application/yaml"
	if json.Valid(data) {
		contentType = "application/json"
	}
	return &api.RawBody{ContentType: contentType, Data: data, Header: header}, nil
}

func newSemanticModelCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "model", Short: "Read, check, save, convert and delete a semantic catalog's model document"}

	var as, exportModel string
	get := &cobra.Command{
		Use:   "get CATALOG",
		Short: "The stored model document (json or yaml), or one model as Apache Ossie",
		Long: `Prints the model document stored on a semantic catalog. --as yaml prints it as YAML, --as ossie one model
as an Apache Ossie document for another tool (--model when the catalog has several). The revision to send back
with "model save --if-match" is printed on stderr.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			project, client, err := projectClient()
			if err != nil {
				return err
			}
			id, err := semanticCatalog(args[0])
			if err != nil {
				return err
			}
			base := semanticPath(project, "/catalogs/"+url.PathEscape(id)+"/model")
			switch strings.ToLower(as) {
			case "ossie":
				q := url.Values{}
				if exportModel != "" {
					q.Set("model", exportModel)
				}
				var out ossieDocument
				if err := client.Get(rt.Ctx, base+"/ossie", q, &out); err != nil {
					return err
				}
				return out.print()
			case "", "json", "yaml":
			default:
				return api.Exit(api.ExitUsage, "--as is json, yaml or ossie")
			}
			q := url.Values{}
			if strings.EqualFold(as, "yaml") {
				q.Set("format", "yaml")
			}
			var raw []byte
			resp, err := client.Do(rt.Ctx, http.MethodGet, base, q, nil, &raw)
			if err != nil {
				return err
			}
			if etag := resp.Header.Get("ETag"); etag != "" {
				rt.note("revision: %s", etag)
			}
			if strings.EqualFold(as, "yaml") {
				_, err = fmt.Fprint(rt.Out, string(raw))
				return err
			}
			var doc any
			if err := json.Unmarshal(raw, &doc); err != nil {
				return err
			}
			return rt.print(doc)
		},
	}
	get.Flags().StringVar(&as, "as", "json", "json, yaml or ossie")
	get.Flags().StringVar(&exportModel, "model", "", "for --as ossie: the model to export when the catalog has several")

	validate := &cobra.Command{
		Use:   "validate CATALOG FILE",
		Short: "Check a model document (JSON or YAML; - for stdin) and list every problem; nothing is stored",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			project, client, err := projectClient()
			if err != nil {
				return err
			}
			id, err := semanticCatalog(args[0])
			if err != nil {
				return err
			}
			body, err := documentBody(args[1], nil)
			if err != nil {
				return err
			}
			var out struct {
				Valid    bool     `json:"valid"`
				Models   []string `json:"models"`
				Problems []string `json:"problems"`
			}
			if _, err := client.Do(rt.Ctx, http.MethodPost, semanticPath(project, "/catalogs/"+url.PathEscape(id)+"/model/validate"), nil, body, &out); err != nil {
				return err
			}
			if err := rt.print(out); err != nil {
				return err
			}
			if !out.Valid {
				return api.Exit(api.ExitInvalid, "the document has %d problem(s)", len(out.Problems))
			}
			return nil
		},
	}

	var ifMatch string
	save := &cobra.Command{
		Use:   "save CATALOG FILE",
		Short: "Replace a semantic catalog's model document (JSON or YAML; - for stdin)",
		Long: `Validates the document and replaces the catalog's model with it; it takes effect at once for everyone who
queries the catalog. With --if-match (the revision "model get" printed) the save is refused with a conflict when
someone saved the model in between.`,
		Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			project, client, err := projectClient()
			if err != nil {
				return err
			}
			id, err := semanticCatalog(args[0])
			if err != nil {
				return err
			}
			header := http.Header{}
			if ifMatch != "" {
				etag := ifMatch
				if !strings.HasPrefix(etag, "\"") && !strings.HasPrefix(etag, "W/") {
					etag = strconv.Quote(etag)
				}
				header.Set("If-Match", etag)
			}
			body, err := documentBody(args[1], header)
			if err != nil {
				return err
			}
			var out any
			resp, err := client.Do(rt.Ctx, http.MethodPut, semanticPath(project, "/catalogs/"+url.PathEscape(id)+"/model"), nil, body, &out)
			if err != nil {
				return err
			}
			if resp.Status == 0 {
				return nil
			}
			if etag := resp.Header.Get("ETag"); etag != "" {
				rt.note("revision: %s", etag)
			}
			return rt.print(out)
		},
	}
	save.Flags().StringVar(&ifMatch, "if-match", "", "the revision the document was edited from; refuse the save if the model changed since")

	impact := &cobra.Command{
		Use:   "delete-impact CATALOG",
		Short: "What deleting the model would remove: models, explores, saved questions, kept tables, sharing",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			project, client, err := projectClient()
			if err != nil {
				return err
			}
			id, err := semanticCatalog(args[0])
			if err != nil {
				return err
			}
			var out any
			if err := client.Get(rt.Ctx, semanticPath(project, "/catalogs/"+url.PathEscape(id)+"/model/delete-impact"), nil, &out); err != nil {
				return err
			}
			return rt.print(out)
		},
	}

	del := &cobra.Command{
		Use:   "delete CATALOG",
		Short: "Delete a semantic catalog's model document; shows what it removes and asks first",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			project, client, err := projectClient()
			if err != nil {
				return err
			}
			id, err := semanticCatalog(args[0])
			if err != nil {
				return err
			}
			base := semanticPath(project, "/catalogs/"+url.PathEscape(id)+"/model")
			var impact struct {
				Catalog    string   `json:"catalog"`
				Models     []string `json:"models"`
				Explores   int      `json:"explores"`
				Questions  int      `json:"questions"`
				Persisted  []string `json:"persisted"`
				SharedWith []string `json:"sharedWith"`
			}
			if err := client.Get(rt.Ctx, base+"/delete-impact", nil, &impact); err != nil {
				return err
			}
			question := fmt.Sprintf("Delete the model of %s (%d model(s), %d explore(s), %d saved question(s)", impact.Catalog,
				len(impact.Models), impact.Explores, impact.Questions)
			if len(impact.Persisted) > 0 {
				question += fmt.Sprintf(", %d kept table(s) dropped", len(impact.Persisted))
			}
			if len(impact.SharedWith) > 0 {
				question += fmt.Sprintf(", shared with %d project(s) whose queries stop answering", len(impact.SharedWith))
			}
			if err := rt.confirm(question + ")?"); err != nil {
				return err
			}
			resp, err := client.Do(rt.Ctx, http.MethodDelete, base, nil, nil, nil)
			if err != nil {
				return err
			}
			if resp.Status != 0 {
				rt.note("Deleted.")
			}
			return nil
		},
	}

	template := &cobra.Command{
		Use:   "template",
		Short: "A starter model document that shows every part of the format",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			project, client, err := projectClient()
			if err != nil {
				return err
			}
			var out any
			if err := client.Get(rt.Ctx, semanticPath(project, "/model-template"), nil, &out); err != nil {
				return err
			}
			return rt.print(out)
		},
	}

	var convertTo string
	convert := &cobra.Command{
		Use:   "convert FILE",
		Short: "Write a model document (- for stdin) as YAML or JSON; nothing is checked or stored",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			to := strings.ToLower(convertTo)
			if to != "yaml" && to != "json" {
				return api.Exit(api.ExitUsage, "--to is yaml or json")
			}
			project, client, err := projectClient()
			if err != nil {
				return err
			}
			body, err := documentBody(args[0], nil)
			if err != nil {
				return err
			}
			var raw []byte
			if _, err := client.Do(rt.Ctx, http.MethodPost, semanticPath(project, "/model/convert"), url.Values{"format": {to}}, body, &raw); err != nil {
				return err
			}
			_, err = fmt.Fprint(rt.Out, string(raw))
			return err
		},
	}
	convert.Flags().StringVar(&convertTo, "to", "yaml", "yaml or json")

	cmd.AddCommand(get, validate, save, impact, del, template, convert)
	return cmd
}

func newSemanticOssieCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "ossie", Short: "Apache Ossie: read another tool's semantic model into a draft Peaka model, or write a draft as Ossie"}
	var name, catalog, format string
	imp := &cobra.Command{
		Use:   "import FILE",
		Short: "Read an Ossie document (YAML or JSON; - for stdin) into a draft model; nothing is stored",
		Long: `Prints the draft model with what did not come across (untranslated) and what saving would refuse
(problems). Save the draft with "peaka semantic model save" after reading both. Export a model with
"peaka semantic model get CATALOG --as ossie".`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			project, client, err := projectClient()
			if err != nil {
				return err
			}
			body, err := documentBody(args[0], nil)
			if err != nil {
				return err
			}
			q := url.Values{}
			for k, v := range map[string]string{"name": name, "catalog": catalog, "format": format} {
				if v != "" {
					q.Set(k, v)
				}
			}
			var out any
			if _, err := client.Do(rt.Ctx, http.MethodPost, semanticPath(project, "/ossie/import"), q, body, &out); err != nil {
				return err
			}
			return rt.print(out)
		},
	}
	imp.Flags().StringVar(&name, "name", "", "model name when the document has none")
	imp.Flags().StringVar(&catalog, "catalog", "", "catalog to read two-part sources (schema.table) in")
	imp.Flags().StringVar(&format, "as", "", "format of the returned model: json (default) or yaml")

	var exportModel, exportFormat string
	exp := &cobra.Command{
		Use:   "export FILE",
		Short: "Write a model document (JSON or YAML; - for stdin) as an Ossie document; nothing is stored",
		Long: `Prints the Ossie document of a draft, saved or not; what only Peaka reads is noted on stderr. For the model
stored on a catalog use "peaka semantic model get CATALOG --as ossie".`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			project, client, err := projectClient()
			if err != nil {
				return err
			}
			body, err := documentBody(args[0], nil)
			if err != nil {
				return err
			}
			q := url.Values{}
			for k, v := range map[string]string{"model": exportModel, "format": exportFormat} {
				if v != "" {
					q.Set(k, v)
				}
			}
			var out ossieDocument
			resp, err := client.Do(rt.Ctx, http.MethodPost, semanticPath(project, "/ossie/export"), q, body, &out)
			if err != nil || resp.Status == 0 {
				return err
			}
			return out.print()
		},
	}
	exp.Flags().StringVar(&exportModel, "model", "", "the model to export when the document has several")
	exp.Flags().StringVar(&exportFormat, "as", "", "yaml (default) or json")
	cmd.AddCommand(imp, exp)
	return cmd
}

// ossieDocument is an Ossie export: the document as text, and what another tool will not see of the model.
type ossieDocument struct {
	Document string   `json:"document"`
	Notes    []string `json:"notes"`
}

func (d ossieDocument) print() error {
	for _, n := range d.Notes {
		rt.note("%s", n)
	}
	_, err := fmt.Fprint(rt.Out, d.Document)
	return err
}

func newSemanticLookmlCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "lookml", Short: "LookML: read views and explores into a draft Peaka model"}
	var name string
	imp := &cobra.Command{
		Use:   "import FILE",
		Short: "Read LookML (- for stdin) into a draft model; nothing is stored",
		Long: `Prints the draft model with what did not come across. Read both, then check the draft with
"peaka semantic model validate" and save it with "peaka semantic model save".`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			project, client, err := projectClient()
			if err != nil {
				return err
			}
			data, err := readInput(args[0])
			if err != nil {
				return err
			}
			q := url.Values{}
			if name != "" {
				q.Set("name", name)
			}
			var out any
			if _, err := client.Do(rt.Ctx, http.MethodPost, semanticPath(project, "/lookml/import"), q, &api.RawBody{ContentType: "text/plain", Data: data}, &out); err != nil {
				return err
			}
			return rt.print(out)
		},
	}
	imp.Flags().StringVar(&name, "name", "", "name of the model it becomes (default: imported)")
	cmd.AddCommand(imp)
	return cmd
}

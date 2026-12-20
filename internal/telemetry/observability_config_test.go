package telemetry

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"

	"go.opentelemetry.io/otel/metric/noop"
	"gopkg.in/yaml.v3"
)

// The checked-in Grafana dashboards and Prometheus alert rules
// (deploy/observability, platform-observability design §11, PR F) are tested
// here against the metric catalogue they query, so a renamed instrument or
// label breaks `make test` instead of silently emptying a panel or an alert.
// promtool's own rule tests run in `make lint-observability`.

const obsDir = "../../deploy/observability"

// resourceLabels are added to every series by the Collector
// (resource_constant_labels) or by Prometheus itself, not by the catalogue.
var resourceLabels = []string{"deployment_environment", "service_name", "host_name", "job", "instance", "le", "otel_scope_name"}

// catalogueNames is every Prometheus series name the instruments produce.
func catalogueNames(t *testing.T) map[string]bool {
	t.Helper()
	mp := noop.NewMeterProvider()
	var defs []Def
	defs = append(defs, NewCommon(mp, "test").Catalogue()...)
	defs = append(defs, NewControlPlane(mp, ControlPlaneOptions{}).Catalogue()...)
	defs = append(defs, NewLauncher(mp, func() int64 { return 0 }).Catalogue()...)
	names := map[string]bool{}
	for _, d := range defs {
		names[d.Name] = true
		// Histograms are exported as _bucket/_sum/_count; a counter or gauge
		// never has those suffixes in the catalogue, so accepting them for
		// every name is harmless.
		for _, s := range []string{"_bucket", "_sum", "_count"} {
			names[d.Name+s] = true
		}
	}
	return names
}

var (
	metricRe   = regexp.MustCompile(`\b((?:harness|launcher)_[a-z_]+)\b`)
	byRe       = regexp.MustCompile(`\b(?:by|without)\s*\(([^)]*)\)`)
	matcherRe  = regexp.MustCompile(`([a-z_]+)\s*(?:=~|!~|!=|=)\s*"`)
	selectorRe = regexp.MustCompile(`\b(?:harness|launcher)_[a-z_]+(\{[^}]*\})?`)
)

// checkPromQL reports catalogue metrics and label keys the expression uses
// that the catalogue does not produce.
func checkPromQL(t *testing.T, where, expr string, names map[string]bool) {
	t.Helper()
	for _, m := range metricRe.FindAllStringSubmatch(expr, -1) {
		if !names[m[1]] {
			t.Errorf("%s: metric %s is not in the telemetry catalogue", where, m[1])
		}
	}
	var keys []string
	for _, m := range byRe.FindAllStringSubmatch(expr, -1) {
		for _, k := range strings.Split(m[1], ",") {
			if k = strings.TrimSpace(k); k != "" {
				keys = append(keys, k)
			}
		}
	}
	for _, m := range matcherRe.FindAllStringSubmatch(expr, -1) {
		keys = append(keys, m[1])
	}
	for _, k := range keys {
		if !slices.Contains(AllowedKeys, k) && !slices.Contains(resourceLabels, k) {
			t.Errorf("%s: label %q is neither a catalogue key nor a resource label", where, k)
		}
	}
}

type dashboard struct {
	UID        string  `json:"uid"`
	Title      string  `json:"title"`
	Editable   bool    `json:"editable"`
	Panels     []panel `json:"panels"`
	Templating struct {
		List []struct {
			Name       string          `json:"name"`
			Type       string          `json:"type"`
			Datasource *dsRef          `json:"datasource"`
			Query      json.RawMessage `json:"query"`
		} `json:"list"`
	} `json:"templating"`
}

type dsRef struct {
	Type string `json:"type"`
	UID  string `json:"uid"`
}

type panel struct {
	Title      string `json:"title"`
	Type       string `json:"type"`
	Datasource *dsRef `json:"datasource"`
	Targets    []struct {
		Datasource *dsRef `json:"datasource"`
		Expr       string `json:"expr"`
		RawSQL     string `json:"rawSql"`
		Query      string `json:"query"`
	} `json:"targets"`
}

func provisionedDatasources(t *testing.T) map[string]string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(obsDir, "grafana/provisioning/datasources/datasources.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var f struct {
		Datasources []struct {
			UID  string `yaml:"uid"`
			Type string `yaml:"type"`
		} `yaml:"datasources"`
	}
	if err := yaml.Unmarshal(b, &f); err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, d := range f.Datasources {
		out[d.UID] = d.Type
	}
	return out
}

// TestDashboards checks D1–D6 (CC-9): all six are provisioned, read-only,
// query only provisioned datasources, and every PromQL query uses catalogue
// metrics and labels and honours the environment variable.
func TestDashboards(t *testing.T) {
	names := catalogueNames(t)
	datasources := provisionedDatasources(t)
	want := map[string]string{ // file → uid
		"d1-fleet.json":        "harness-fleet",
		"d2-loop-quality.json": "harness-loop-quality",
		"d3-single-task.json":  "harness-task",
		"d4-launcher.json":     "harness-launcher",
		"d5-dependencies.json": "harness-dependencies",
		"d6-governance.json":   "harness-governance",
	}
	files, _ := filepath.Glob(filepath.Join(obsDir, "grafana/dashboards/*.json"))
	if len(files) != len(want) {
		t.Fatalf("found %d dashboards %v, want exactly D1–D6", len(files), files)
	}

	promQueries := 0
	for _, f := range files {
		base := filepath.Base(f)
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		var d dashboard
		if err := json.Unmarshal(b, &d); err != nil {
			t.Fatalf("%s: %v", base, err)
		}
		if d.UID != want[base] {
			t.Errorf("%s: uid %q, want %q", base, d.UID, want[base])
		}
		if d.Editable {
			t.Errorf("%s: editable; dashboards are changed in the repo, not the UI (CC-9)", base)
		}
		checkDS := func(where string, ref *dsRef) {
			if ref == nil {
				return
			}
			typ, ok := datasources[ref.UID]
			if !ok {
				t.Errorf("%s: datasource uid %q is not provisioned", where, ref.UID)
			} else if typ != ref.Type {
				t.Errorf("%s: datasource %q has type %q, provisioned as %q", where, ref.UID, ref.Type, typ)
			}
		}
		for _, v := range d.Templating.List {
			checkDS(base+" variable "+v.Name, v.Datasource)
		}
		if len(d.Panels) == 0 {
			t.Errorf("%s: no panels", base)
		}
		for _, p := range d.Panels {
			where := base + " / " + p.Title
			checkDS(where, p.Datasource)
			if p.Type != "row" && p.Type != "text" && len(p.Targets) == 0 {
				t.Errorf("%s: panel has no queries", where)
			}
			for _, tg := range p.Targets {
				checkDS(where, tg.Datasource)
				if tg.Datasource == nil || tg.Datasource.UID != "prometheus" {
					continue
				}
				promQueries++
				checkPromQL(t, where, tg.Expr, names)
				for _, sel := range selectorRe.FindAllStringSubmatch(tg.Expr, -1) {
					if !strings.Contains(sel[1], `deployment_environment=~"$env"`) {
						t.Errorf("%s: selector %q ignores the $env variable", where, sel[0])
					}
				}
			}
		}
	}
	if promQueries < 50 {
		t.Fatalf("only %d Prometheus queries checked; the test proves little", promQueries)
	}
}

// TestDashboardD3_SQL keeps D3's Postgres queries inside what migration 007
// grants grafana_reader, and the task_id variable escaped (SQL injection: a
// textbox value is interpolated into the query text).
func TestDashboardD3_SQL(t *testing.T) {
	b, err := os.ReadFile(filepath.Join(obsDir, "grafana/dashboards/d3-single-task.json"))
	if err != nil {
		t.Fatal(err)
	}
	var d dashboard
	if err := json.Unmarshal(b, &d); err != nil {
		t.Fatal(err)
	}
	var sqls []string
	for _, p := range d.Panels {
		for _, tg := range p.Targets {
			if tg.RawSQL != "" {
				sqls = append(sqls, tg.RawSQL)
			}
		}
	}
	for _, v := range d.Templating.List {
		if v.Datasource != nil && v.Datasource.UID == "postgres" {
			var q string
			if err := json.Unmarshal(v.Query, &q); err != nil {
				t.Fatalf("variable %s: query is not a SQL string: %v", v.Name, err)
			}
			sqls = append(sqls, q)
		}
	}
	if len(sqls) < 5 {
		t.Fatalf("found %d SQL queries in D3; expected the task, stats, timeline, steps and trace variable", len(sqls))
	}

	grant := grantedTaskColumns(t)
	// "FROM x(" is extract(epoch FROM coalesce(…)), not a table.
	tableRe := regexp.MustCompile(`(?i)\b(?:from|join)\s+([a-z_."]+)(\s*\()?`)
	for _, q := range sqls {
		for _, m := range tableRe.FindAllStringSubmatch(q, -1) {
			if m[2] == "" && m[1] != "orchestrator.task_events" && m[1] != "orchestrator.tasks" {
				t.Errorf("D3 query reads %s; grafana_reader can read only orchestrator.task_events and orchestrator.tasks:\n%s", m[1], q)
			}
		}
		if strings.Contains(q, "orchestrator.tasks ") || strings.HasSuffix(q, "orchestrator.tasks") {
			for _, c := range taskColumnsUsed(q) {
				if !grant[c] {
					t.Errorf("D3 query reads tasks.%s, which migration 007 does not grant:\n%s", c, q)
				}
			}
		}
		if strings.Contains(q, "*") && !strings.Contains(q, "count(*)") {
			t.Errorf("D3 query selects *; list columns (tasks is column-granted):\n%s", q)
		}
		rest := strings.ReplaceAll(q, "${task_id:sqlstring}", "")
		if strings.Contains(rest, "task_id}") || strings.Contains(rest, "$task_id") {
			t.Errorf("D3 query interpolates task_id without :sqlstring:\n%s", q)
		}
		if !strings.Contains(q, "${task_id:sqlstring}") {
			t.Errorf("D3 query is not scoped to the task:\n%s", q)
		}
	}
}

// grantedTaskColumns parses the column list of 007's GRANT SELECT (…) ON
// orchestrator.tasks.
func grantedTaskColumns(t *testing.T) map[string]bool {
	t.Helper()
	b, err := os.ReadFile("../../deploy/migrations/007_observability_roles.sql")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?s)GRANT SELECT \(([^)]*)\) ON orchestrator\.tasks TO grafana_reader`).FindSubmatch(b)
	if m == nil {
		t.Fatal("007 has no column GRANT on orchestrator.tasks")
	}
	cols := map[string]bool{}
	for _, c := range strings.Split(string(m[1]), ",") {
		cols[strings.TrimSpace(c)] = true
	}
	for _, sensitive := range []string{"description", "prior_findings"} {
		if cols[sensitive] {
			t.Errorf("007 grants tasks.%s to grafana_reader (task text / agent output, SEC-2)", sensitive)
		}
	}
	return cols
}

// taskColumnsUsed returns the identifiers a query over tasks names, minus SQL
// words, aliases and functions. Over-reporting only makes the test stricter.
func taskColumnsUsed(q string) []string {
	q = regexp.MustCompile(`\$\{[^}]*\}|'[^']*'`).ReplaceAllString(q, " ")
	q = regexp.MustCompile(`(?i)\bAS\s+[a-z_]+`).ReplaceAllString(q, " ")
	q = regexp.MustCompile(`(?i)\b[a-z_]+\s*\(`).ReplaceAllString(q, " ")
	skip := map[string]bool{"select": true, "from": true, "where": true, "and": true, "or": true, "epoch": true,
		"orchestrator": true, "tasks": true, "now": true, "order": true, "by": true, "limit": true}
	var out []string
	for _, w := range regexp.MustCompile(`[a-z_]+`).FindAllString(strings.ToLower(q), -1) {
		if !skip[w] {
			out = append(out, w)
		}
	}
	return out
}

type ruleFile struct {
	Groups []struct {
		Name  string `yaml:"name"`
		Rules []struct {
			Alert       string            `yaml:"alert"`
			Expr        string            `yaml:"expr"`
			Labels      map[string]string `yaml:"labels"`
			Annotations map[string]string `yaml:"annotations"`
		} `yaml:"rules"`
	} `yaml:"groups"`
}

// TestAlertRules checks AL-1…AL-3 and criterion 12 statically: every SLO with
// a metric today has a rule; every rule has a severity, an SLO, a runbook
// entry that exists, and a promtool test; policy outcomes never page.
func TestAlertRules(t *testing.T) {
	names := catalogueNames(t)
	files, _ := filepath.Glob(filepath.Join(obsDir, "prometheus/rules/*.yml"))
	if len(files) == 0 {
		t.Fatal("no rule files")
	}
	runbook, err := os.ReadFile("../../docs/runbooks/observability.md")
	if err != nil {
		t.Fatal(err)
	}
	anchors := markdownAnchors(string(runbook))
	tests := readAll(t, filepath.Join(obsDir, "prometheus/tests"), "*_test.yml")

	slos := map[string]bool{}
	alerts := 0
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		var rf ruleFile
		if err := yaml.Unmarshal(b, &rf); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		for _, g := range rf.Groups {
			for _, r := range g.Rules {
				if r.Alert == "" {
					continue
				}
				alerts++
				where := filepath.Base(f) + " " + r.Alert
				checkPromQL(t, where, r.Expr, names)
				sev := r.Labels["severity"]
				if !slices.Contains([]string{"page", "warn", "notify"}, sev) {
					t.Errorf("%s: severity %q, want page|warn|notify", where, sev)
				}
				if r.Labels["slo"] == "" {
					t.Errorf("%s: no slo label", where)
				}
				slos[r.Labels["slo"]] = true
				url := r.Annotations["runbook_url"]
				anchor, ok := strings.CutPrefix(url, "docs/runbooks/observability.md#")
				if !ok || !anchors[anchor] {
					t.Errorf("%s: runbook_url %q has no matching heading in docs/runbooks/observability.md (AL-2)", where, url)
				}
				if r.Annotations["summary"] == "" {
					t.Errorf("%s: no summary", where)
				}
				if !strings.Contains(tests, "alertname: "+r.Alert) {
					t.Errorf("%s: no promtool test (prometheus/tests)", where)
				}
				// AL-3: a rule over policy outcomes must not page.
				for _, policy := range []string{"harness_policy_outcomes_total", "harness_pdp_decisions_total", "harness_approvals_total"} {
					if strings.Contains(r.Expr, policy) && sev == "page" {
						t.Errorf("%s: pages on %s; policy outcomes never page (AL-3)", where, policy)
					}
				}
			}
		}
	}
	// SLO-7 (audit chain) arrives with its metric in PR G.
	for _, s := range []string{"1", "2", "3", "4", "5", "6", "8", "9", "D-1"} {
		if !slos[s] {
			t.Errorf("no alert rule for SLO %s (AL-1)", s)
		}
	}
	if alerts < 9 {
		t.Fatalf("found %d alerts; expected one or more per SLO", alerts)
	}
}

// markdownAnchors returns GitHub-style heading anchors.
func markdownAnchors(md string) map[string]bool {
	out := map[string]bool{}
	clean := regexp.MustCompile(`[^a-z0-9 _-]`)
	for _, line := range strings.Split(md, "\n") {
		if !strings.HasPrefix(line, "#") {
			continue
		}
		h := strings.ToLower(strings.TrimSpace(strings.TrimLeft(line, "#")))
		out[strings.ReplaceAll(clean.ReplaceAllString(h, ""), " ", "-")] = true
	}
	return out
}

func readAll(t *testing.T, dir, pattern string) string {
	t.Helper()
	files, _ := filepath.Glob(filepath.Join(dir, pattern))
	sort.Strings(files)
	var sb strings.Builder
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		sb.Write(b)
	}
	return sb.String()
}

package metrics

import (
	"bufio"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// The metrics catalog in docs/operations/metrics.md is a stable interface for
// external consumers. TestMetricsCatalog keeps it honest: every
// karpenter_scaleway_* metric defined in the code must be listed there with
// the same type and labels, and every metric the chart alerts or dashboard
// use must exist.

const (
	repoRoot    = "../.."
	catalogPath = "docs/operations/metrics.md"
	metricPref  = "karpenter_scaleway_"
)

type metricDef struct {
	Type   string // counter, gauge, histogram, summary
	Labels []string
	Where  string // file:line, for error messages
}

// constructorType maps prometheus.NewXxx to the metric type; the bool is
// true for the *Vec variants, which take a label slice.
var constructorType = map[string]struct {
	typ string
	vec bool
}{
	"NewCounter":      {"counter", false},
	"NewCounterVec":   {"counter", true},
	"NewGauge":        {"gauge", false},
	"NewGaugeVec":     {"gauge", true},
	"NewHistogram":    {"histogram", false},
	"NewHistogramVec": {"histogram", true},
	"NewSummary":      {"summary", false},
	"NewSummaryVec":   {"summary", true},
}

// codeMetrics parses every non-test Go file under pkg/ and cmd/ and returns
// the metrics built with prometheus.NewXxx whose name starts with metricPref.
func codeMetrics(t *testing.T) map[string]metricDef {
	t.Helper()
	out := map[string]metricDef{}
	fset := token.NewFileSet()
	for _, dir := range []string{"pkg", "cmd"} {
		err := filepath.WalkDir(filepath.Join(repoRoot, dir), func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			f, err := parser.ParseFile(fset, path, nil, 0)
			if err != nil {
				return err
			}
			ast.Inspect(f, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				pkg, ok := sel.X.(*ast.Ident)
				if !ok || pkg.Name != "prometheus" {
					return true
				}
				ctor, ok := constructorType[sel.Sel.Name]
				if !ok || len(call.Args) == 0 {
					return true
				}
				where := fset.Position(call.Pos()).String()
				name, ok := optsName(t, call.Args[0], where)
				if !ok || !strings.HasPrefix(name, metricPref) {
					return true
				}
				def := metricDef{Type: ctor.typ, Labels: []string{}, Where: where}
				if ctor.vec {
					def.Labels = stringSlice(t, call.Args[1], where)
				}
				if prev, dup := out[name]; dup {
					t.Errorf("%s: metric %s already defined at %s", where, name, prev.Where)
				}
				out[name] = def
				return true
			})
			return nil
		})
		if err != nil {
			t.Fatalf("walking %s: %v", dir, err)
		}
	}
	return out
}

// optsName returns the Name field of a prometheus.XxxOpts literal. Names must
// be plain string literals without Namespace/Subsystem so this test (and a
// grep) can see them.
func optsName(t *testing.T, expr ast.Expr, where string) (string, bool) {
	t.Helper()
	if u, ok := expr.(*ast.UnaryExpr); ok && u.Op == token.AND {
		expr = u.X
	}
	lit, ok := expr.(*ast.CompositeLit)
	if !ok {
		t.Errorf("%s: metric options must be a composite literal", where)
		return "", false
	}
	name := ""
	for _, el := range lit.Elts {
		kv, ok := el.(*ast.KeyValueExpr)
		if !ok {
			continue
		}
		key, _ := kv.Key.(*ast.Ident)
		if key == nil {
			continue
		}
		switch key.Name {
		case "Namespace", "Subsystem":
			t.Errorf("%s: set the full metric name in Name, not %s", where, key.Name)
		case "Name":
			bl, ok := kv.Value.(*ast.BasicLit)
			if !ok || bl.Kind != token.STRING {
				t.Errorf("%s: metric Name must be a string literal", where)
				return "", false
			}
			s, err := strconv.Unquote(bl.Value)
			if err != nil {
				t.Errorf("%s: %v", where, err)
				return "", false
			}
			name = s
		}
	}
	return name, name != ""
}

// stringSlice returns the values of a []string{...} literal.
func stringSlice(t *testing.T, expr ast.Expr, where string) []string {
	t.Helper()
	lit, ok := expr.(*ast.CompositeLit)
	if !ok {
		t.Errorf("%s: metric labels must be a []string literal", where)
		return nil
	}
	out := make([]string, 0, len(lit.Elts))
	for _, el := range lit.Elts {
		bl, ok := el.(*ast.BasicLit)
		if !ok || bl.Kind != token.STRING {
			t.Errorf("%s: metric labels must be string literals", where)
			continue
		}
		s, _ := strconv.Unquote(bl.Value)
		out = append(out, s)
	}
	return out
}

var (
	catalogRow   = regexp.MustCompile("^\\|\\s*`(" + metricPref + "[a-z0-9_]+)`\\s*\\|\\s*([a-z]+)\\s*\\|([^|]*)\\|")
	backticked   = regexp.MustCompile("`([a-z0-9_]+)`")
	metricInText = regexp.MustCompile(metricPref + "[a-z0-9_]+")
)

// catalogMetrics parses the table of docs/operations/metrics.md.
func catalogMetrics(t *testing.T) map[string]metricDef {
	t.Helper()
	f, err := os.Open(filepath.Join(repoRoot, catalogPath))
	if err != nil {
		t.Fatalf("opening catalog: %v", err)
	}
	defer func() { _ = f.Close() }()
	out := map[string]metricDef{}
	sc := bufio.NewScanner(f)
	line := 0
	for sc.Scan() {
		line++
		m := catalogRow.FindStringSubmatch(sc.Text())
		if m == nil {
			continue
		}
		labels := []string{}
		for _, l := range backticked.FindAllStringSubmatch(m[3], -1) {
			labels = append(labels, l[1])
		}
		where := catalogPath + ":" + strconv.Itoa(line)
		if prev, dup := out[m[1]]; dup {
			t.Errorf("%s: %s already listed at %s", where, m[1], prev.Where)
		}
		out[m[1]] = metricDef{Type: m[2], Labels: labels, Where: where}
	}
	if err := sc.Err(); err != nil {
		t.Fatalf("reading catalog: %v", err)
	}
	return out
}

// baseName strips the series suffixes Prometheus adds to histograms and
// summaries.
func baseName(name string, catalog map[string]metricDef) string {
	if _, ok := catalog[name]; ok {
		return name
	}
	for _, suf := range []string{"_bucket", "_count", "_sum"} {
		if b, ok := strings.CutSuffix(name, suf); ok {
			return b
		}
	}
	return name
}

func TestMetricsCatalog(t *testing.T) {
	code := codeMetrics(t)
	catalog := catalogMetrics(t)
	if len(code) == 0 || len(catalog) == 0 {
		t.Fatalf("found %d metrics in code and %d in %s: the parser is broken", len(code), len(catalog), catalogPath)
	}

	for name, def := range code {
		doc, ok := catalog[name]
		if !ok {
			t.Errorf("%s: %s is not listed in %s", def.Where, name, catalogPath)
			continue
		}
		if doc.Type != def.Type {
			t.Errorf("%s: %s is a %s, %s says %s", def.Where, name, def.Type, doc.Where, doc.Type)
		}
		a, b := append([]string(nil), def.Labels...), append([]string(nil), doc.Labels...)
		sort.Strings(a)
		sort.Strings(b)
		if strings.Join(a, ",") != strings.Join(b, ",") {
			t.Errorf("%s: %s has labels %v, %s says %v", def.Where, name, def.Labels, doc.Where, doc.Labels)
		}
	}
	for name, doc := range catalog {
		if _, ok := code[name]; !ok {
			t.Errorf("%s: %s is listed but no longer defined in the code", doc.Where, name)
		}
	}

	// The chart's alerts and dashboard may only use catalogued metrics.
	for _, rel := range []string{
		"charts/karpenter-scaleway/templates/prometheusrule.yaml",
		"charts/karpenter-scaleway/dashboards/karpenter-scaleway.json",
	} {
		raw, err := os.ReadFile(filepath.Join(repoRoot, rel))
		if err != nil {
			t.Fatalf("reading %s: %v", rel, err)
		}
		for _, name := range metricInText.FindAllString(string(raw), -1) {
			if _, ok := catalog[baseName(name, catalog)]; !ok {
				t.Errorf("%s uses %s, which is not in %s", rel, name, catalogPath)
			}
		}
	}
}

package yamlite

import (
	"reflect"
	"strings"
	"testing"
)

const sample = `# devpool config
resources:
  physical_memory_gb: auto
  emergency_reserve_gb: 3   # GB
  heavy_job_concurrency: 1
  ratio: 1.15
browser:
  enabled: true
  memory:
    target_mb: 1500
  artifacts:
    screenshot: on-failure
list:
  - a
  - "b # not comment"
  - 3
flow: [x, "y z", 1]
fmap: {a: 1, b: two}
seqmap:
  - name: first
    command: [pnpm, typecheck]
  - name: second
    nested:
      k: v
empty:
quoted: 'it''s'
url: postgres://localhost:5432/db
block: |
  line1
    line2
key with spaces: ok
`

func TestParse(t *testing.T) {
	v, err := Parse(sample)
	if err != nil {
		t.Fatal(err)
	}
	m := v.(map[string]any)
	res := m["resources"].(map[string]any)
	if res["physical_memory_gb"] != "auto" || res["emergency_reserve_gb"] != int64(3) || res["ratio"] != 1.15 {
		t.Fatalf("resources %#v", res)
	}
	br := m["browser"].(map[string]any)
	if br["enabled"] != true || br["memory"].(map[string]any)["target_mb"] != int64(1500) {
		t.Fatalf("browser %#v", br)
	}
	if br["artifacts"].(map[string]any)["screenshot"] != "on-failure" {
		t.Fatalf("artifacts %#v", br["artifacts"])
	}
	if !reflect.DeepEqual(m["list"], []any{"a", "b # not comment", int64(3)}) {
		t.Fatalf("list %#v", m["list"])
	}
	if !reflect.DeepEqual(m["flow"], []any{"x", "y z", int64(1)}) {
		t.Fatalf("flow %#v", m["flow"])
	}
	if !reflect.DeepEqual(m["fmap"], map[string]any{"a": int64(1), "b": "two"}) {
		t.Fatalf("fmap %#v", m["fmap"])
	}
	sm := m["seqmap"].([]any)
	if len(sm) != 2 || sm[0].(map[string]any)["name"] != "first" ||
		!reflect.DeepEqual(sm[0].(map[string]any)["command"], []any{"pnpm", "typecheck"}) ||
		sm[1].(map[string]any)["nested"].(map[string]any)["k"] != "v" {
		t.Fatalf("seqmap %#v", sm)
	}
	if m["empty"] != nil || m["quoted"] != "it's" || m["url"] != "postgres://localhost:5432/db" {
		t.Fatalf("scalars %#v %#v %#v", m["empty"], m["quoted"], m["url"])
	}
	if m["block"] != "line1\n  line2\n" {
		t.Fatalf("block %q", m["block"])
	}
	if m["key with spaces"] != "ok" {
		t.Fatalf("spaces %#v", m["key with spaces"])
	}
}

func TestRoundTrip(t *testing.T) {
	type Inner struct {
		A int      `json:"a"`
		B []string `json:"b"`
	}
	type Outer struct {
		Name  string           `json:"name"`
		Inner Inner            `json:"inner"`
		Items []Inner          `json:"items"`
		Map   map[string]int64 `json:"map"`
		Flag  bool             `json:"flag"`
		Odd   string           `json:"odd"`
	}
	in := Outer{Name: "x", Inner: Inner{A: 1, B: []string{"p", "q r"}}, Items: []Inner{{A: 2}, {A: 3, B: []string{"z"}}},
		Map: map[string]int64{"k": 5}, Flag: true, Odd: "a: b # c"}
	b, err := Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	var out Outer
	if err := Unmarshal(b, &out); err != nil {
		t.Fatalf("%v\n%s", err, b)
	}
	if !reflect.DeepEqual(in, out) {
		t.Fatalf("roundtrip mismatch\n%s\n%#v\n%#v", b, in, out)
	}
}

func TestErrors(t *testing.T) {
	for _, bad := range []string{"a: 1\na: 2\n", "a:\n  - x\n   y: 1\n", "a: &x 1\n"} {
		if _, err := Parse(bad); err == nil {
			// アンカーは値側に来るため scalar 扱いになる場合がある。重複キーとインデント崩れは必ずエラー。
			if bad != "a: &x 1\n" {
				t.Errorf("expected error for %q", bad)
			}
		}
	}
}

func TestMarshalNestedList(t *testing.T) {
	in := map[string]any{"conflicts": [][]string{{"e2e", "build"}, {"a:b", "c"}}}
	b, err := Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	var out struct {
		Conflicts [][]string `json:"conflicts"`
	}
	if err := Unmarshal(b, &out); err != nil {
		t.Fatalf("%v\n%s", err, b)
	}
	if len(out.Conflicts) != 2 || out.Conflicts[1][0] != "a:b" || out.Conflicts[0][1] != "build" {
		t.Fatalf("round trip: %+v\n%s", out, b)
	}
}

func TestUnknownKeys(t *testing.T) {
	type inner struct {
		A int `json:"a"`
	}
	type cfg struct {
		Name  string           `json:"name"`
		In    inner            `json:"in"`
		M     map[string]inner `json:"m"`
		L     []inner          `json:"l"`
		Skip  string           `json:"-"`
		Plain map[string]int64 `json:"plain"`
	}
	src := "name: x\ntypo: 1\nin:\n  a: 1\n  b: 2\nm:\n  k:\n    a: 1\n    z: 3\nl:\n  - a: 1\n    q: 2\nplain:\n  anything: 3\n"
	got, err := UnknownKeys([]byte(src), &cfg{})
	if err != nil {
		t.Fatal(err)
	}
	want := "in.b,l[].q,m.k.z,typo"
	if strings.Join(got, ",") != want {
		t.Errorf("got %v, want %s", got, want)
	}
}

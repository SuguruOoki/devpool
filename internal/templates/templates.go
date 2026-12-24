// Package templates はプロジェクト設定の雛形（devpool project add --template）。
package templates

import (
	"embed"
	"sort"
	"strings"
)

//go:embed projects/*.yaml
var fs embed.FS

// Project は雛形の YAML を返す。
func Project(name string) ([]byte, bool) {
	b, err := fs.ReadFile("projects/" + name + ".yaml")
	if err != nil {
		return nil, false
	}
	return b, true
}

// ProjectNames は利用できる雛形の名前。
func ProjectNames() []string {
	ents, _ := fs.ReadDir("projects")
	var out []string
	for _, e := range ents {
		out = append(out, strings.TrimSuffix(e.Name(), ".yaml"))
	}
	sort.Strings(out)
	return out
}

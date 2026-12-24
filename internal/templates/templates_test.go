package templates_test

import (
	"slices"
	"testing"

	"github.com/SuguruOoki/devpool/internal/config"
	"github.com/SuguruOoki/devpool/internal/templates"
)

func TestBuiltInProjects(t *testing.T) {
	if got := templates.ProjectNames(); !slices.Equal(got, []string{"generic", "go", "pnpm", "vite"}) {
		t.Fatal(got)
	}
	for _, name := range templates.ProjectNames() {
		t.Run(name, func(t *testing.T) {
			body, ok := templates.Project(name)
			if !ok {
				t.Fatal("template not embedded")
			}
			pr, err := config.ParseProject(body)
			if err != nil {
				t.Fatal(err)
			}
			if pr.Name != name || len(pr.Warnings) != 0 || len(pr.Match.GitCommonDirs)+len(pr.Match.RemotePatterns) != 0 {
				t.Fatal("template should be generic and valid", pr.Name, pr.Warnings, pr.Match)
			}
			if name == "generic" && len(pr.Kinds) != 0 {
				t.Fatal("unexpected default command")
			}
			if name != "generic" {
				for _, kind := range []string{"unit-test", "build"} {
					k := pr.Kinds[kind]
					if len(k.Command) == 0 || k.EstimateMB <= 0 || k.Dir != "." {
						t.Fatal(kind, k)
					}
				}
			}
			if (name == "go") != (pr.DefaultMode == "sandbox") || (name == "vite") != (pr.ServerProfile == "vite") {
				t.Fatal("wrong execution mode", pr.DefaultMode, pr.ServerProfile)
			}
		})
	}
}

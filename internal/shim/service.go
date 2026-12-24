package shim

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/SuguruOoki/devpool/internal/config"
)

// Server is a closed list of development entry points. It never carries
// command lines, environment values or a session ID into status / history.
type Server struct {
	Role         string `json:"role"`
	Watch        bool   `json:"watch"`
	Port         int    `json:"port,omitempty"`
	portExplicit bool
	Mode         string `json:"-"`
	Reject       string `json:"reject,omitempty"`
}

func ReadPackageScripts(dir string) (map[string]string, error) {
	b, err := os.ReadFile(filepath.Join(dir, "package.json"))
	if err != nil {
		return nil, err
	}
	var pkg struct {
		Scripts map[string]string `json:"scripts"`
	}
	if err := json.Unmarshal(b, &pkg); err != nil {
		return nil, err
	}
	return pkg.Scripts, nil
}

// NodeCandidate is intentionally cheap. Most invocations (including node
// running pnpm itself) must exec through without reading Git or config.
func NodeCandidate(args []string) bool {
	for _, a := range args {
		switch filepath.Base(a) {
		case "vite.js":
			return true
		}
	}
	return false
}

func fileAt(dir, path string) string {
	if !filepath.IsAbs(path) {
		path = filepath.Join(dir, path)
	}
	return filepath.Clean(path)
}

// Node's memory flags precede the entry file. Skip only the options with
// known arity and literal numeric arguments. Never search past -e, --test,
// --check or another program to find a string resembling an entry file.
func nodeProgram(args []string) ([]string, bool) {
	watch := false
	for len(args) > 0 {
		name, val, eq := strings.Cut(args[0], "=")
		switch strings.ReplaceAll(name, "_", "-") {
		case "--max-old-space-size", "--max-semi-space-size":
			if !eq && len(args) > 1 {
				args = args[1:]
				val = args[0]
			}
			if _, err := strconv.ParseUint(val, 10, 32); err != nil {
				return nil, false
			}
			args = args[1:]
			continue
		}
		if strings.HasPrefix(args[0], "--inspect=127.0.0.1:") || strings.HasPrefix(args[0], "--inspect=localhost:") {
			args = args[1:]
			continue
		}
		switch args[0] {
		case "--watch", "--watch-preserve-output":
			watch = true
		case "--enable-source-maps", "--inspect", "--inspect-brk", "--env-file=.env", "--no-warnings", "--no-deprecation":
		case "--":
			return args[1:], watch
		default:
			return args, watch
		}
		args = args[1:]
	}
	return nil, watch
}

func viteArgs(args []string) Server {
	s := Server{Role: "vite", Watch: true, Port: 5173, Mode: "development"}
	for i := 0; i < len(args); i++ {
		key, v, eq := strings.Cut(args[i], "=")
		switch key {
		case "--", "--strictPort", "--force", "--clearScreen", "--no-clearScreen", "--cors", "--debug", "--profile", "--open", "--strict-port":
			continue
		case "--host", "--port", "--mode", "-m", "--logLevel", "-l", "--base", "--config", "-c", "--filter", "-f":
			if !eq && i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
				i++
				v = args[i]
			}
			switch key {
			case "--host":
				if v != "localhost" && v != "127.0.0.1" && v != "::1" {
					s.Reject = "管理する Vite サーバーにはループバックアドレスを指定してください"
					return s
				}
			case "--config", "-c":
				s.Reject = "管理対象の Vite 設定はルートの標準ファイルを使用してください"
				return s
			case "--port":
				port, err := strconv.Atoi(v)
				if err != nil || port < 1 || port > 65535 || s.portExplicit {
					s.Reject = "Vite のポートを一意に確認できません"
					return s
				}
				s.portExplicit = true
				s.Port = port
			case "--mode", "-m":
				if v == "" || strings.Trim(v, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-_") != "" {
					s.Reject = "Vite のモードを確認できません"
					return s
				}
				s.Mode = v
			}
		case "dev", "serve", ".":
			if i != 0 {
				return Server{}
			}
		default:
			// build / preview / optimize, arbitrary roots and unknown CLI
			// syntax must not turn a finite job into a persistent server.
			return Server{}
		}
	}
	return s
}

// MatchServer handles only an explicitly registered profile, never general
// "node <anything>". An explicit scripts entry (including deny and pass)
// wins. It does not run a package script or shell expansion.
func MatchServer(name string, args []string, cwd string, p *config.Project, root string) Server {
	if p == nil || p.ServerProfile != "vite" || root == "" {
		return Server{}
	}
	cwd, err := filepath.EvalSymlinks(cwd)
	if err != nil {
		return Server{}
	}
	root, err = filepath.EvalSymlinks(root)
	if err != nil || relPackageRoot(root, cwd) != "." {
		return Server{}
	}
	if name == "node" {
		args, _ = nodeProgram(args)
		if len(args) > 0 {
			path := relPackageRoot(root, fileAt(cwd, args[0]))
			if strings.Contains("/"+path, "/node_modules/") && strings.HasSuffix(path, "/vite/bin/vite.js") {
				return viteArgs(args[1:])
			}
		}
		return Server{}
	}
	if name != "pnpm" {
		return Server{}
	}
	for _, arg := range args {
		switch arg {
		case "-h", "--help", "-v", "--version", "--shell-mode":
			return Server{}
		}
	}
	d := Classify(args, cwd, p, root, ReadPackageScripts)
	if d.Recursive || d.Script == "" || d.Action == ActionDeny {
		return Server{}
	}
	if _, _, ok := lookupProjectScript(p, d, d.Script, d.Exec, root); ok {
		return Server{}
	}
	dir, err := filepath.EvalSymlinks(d.PackageDir)
	if err != nil {
		return Server{}
	}
	if dir != root || len(d.Filters) != 0 {
		return Server{}
	}
	if d.Exec && d.Script == "vite" {
		return viteArgs(d.Args)
	}
	// Only a plain "vite" package script is unambiguous. A shell wrapper
	// can start more than one server, inject flags or run arbitrary tasks.
	if !d.Exec && d.Script == "dev" {
		scripts, err := ReadPackageScripts(dir)
		if err == nil && strings.TrimSpace(scripts["dev"]) == "vite" {
			return viteArgs(d.Args)
		}
	}
	return Server{}
}

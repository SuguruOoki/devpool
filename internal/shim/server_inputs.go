package shim

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
)

// ServerInputs contains only public resource numbers. Key is a private,
// in-memory comparison value. Do not persist even the hashes of .env files.
type ServerInputs struct {
	Server
	Key [32]byte `json:"-"`
}

func readServerFile(root *os.Root, name string) ([]byte, error) {
	fi, err := root.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil || !fi.Mode().IsRegular() || fi.Size() > 1<<20 {
		return nil, errors.New("設定が通常ファイルではないか大きすぎます")
	}
	f, err := root.Open(name)
	if err != nil {
		return nil, errors.New("設定を開けません")
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, (1<<20)+1))
	if err != nil || len(b) > 1<<20 {
		return nil, errors.New("設定を読み取れません")
	}
	return b, nil
}

// InspectServer is shared by the read-only diagnostic and the daemon.
// Re-evaluate at launch as well as admission to catch a changed config in queue.
func InspectServer(s Server, root, head, cwd string, argv, env []string) (ServerInputs, error) {
	i := ServerInputs{Server: s}
	if s.Reject != "" {
		return i, errors.New(s.Reject)
	}
	if s.Role == "" {
		return i, errors.New("管理対象の起動ではありません")
	}
	dir, err := os.OpenRoot(root)
	if err != nil {
		return i, errors.New("Worktree を確認できません")
	}
	defer dir.Close()
	h := sha256.New()
	part := func(v string) { fmt.Fprintf(h, "%d:", len(v)); io.WriteString(h, v) }
	for _, v := range []string{root, head, cwd, s.Role, strings.Join(argv, "\x00")} {
		part(v)
	}
	var values []string
	for _, kv := range env {
		name, _, _ := strings.Cut(kv, "=")
		switch name {
		case "_", "SHLVL", "CODEX_THREAD_ID", "CLAUDE_CODE_SESSION_ID", "ORCA_AGENT_SESSION_ID", "DEVPOOL_SESSION", "DEVPOOL_AGENT", "DEVPOOL_QUIET", "CLAUDECODE":
			continue
		}
		values = append(values, kv)
	}
	slices.Sort(values)
	part(strings.Join(values, "\x00"))
	files := []string{
		"package.json", ".env", ".env.local", ".env." + s.Mode, ".env." + s.Mode + ".local",
		"vite.config.ts", "vite.config.mts", "vite.config.cts",
		"vite.config.js", "vite.config.mjs", "vite.config.cjs",
	}
	for _, name := range files {
		data, e := readServerFile(dir, name)
		if e != nil {
			return i, fmt.Errorf("%s の確認に失敗しました（%w）", name, e)
		}
		part(name)
		if data == nil {
			part("absent")
		} else {
			part("file")
			part(string(data))
		}
	}
	copy(i.Key[:], h.Sum(nil))
	return i, nil
}

package ipc

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
)

// WriteMCPConfig は 0700 の run 内に、接続先を含むセッション専用ファイルを排他的に作る。
// IPC で受け渡すのはベース名だけ。PID が再利用されても他のセッションを上書きしない。
func WriteMCPConfig(run, endpoint string) (string, error) {
	f, err := os.CreateTemp(run, "mcp-*.json")
	if err != nil {
		return "", err
	}
	err = json.NewEncoder(f).Encode(map[string]string{"wsEndpoint": endpoint})
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		_ = os.Remove(f.Name())
		return "", err
	}
	return filepath.Base(f.Name()), nil
}

func MCPConfigPath(run, name string) (string, error) {
	if filepath.Base(name) != name || !strings.HasPrefix(name, "mcp-") || !strings.HasSuffix(name, ".json") {
		return "", os.ErrInvalid
	}
	return filepath.Join(run, name), nil
}

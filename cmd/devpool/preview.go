package main

import (
	"encoding/json"
	"fmt"
	"os"
	"time"

	"github.com/SuguruOoki/devpool/internal/core"
	"github.com/SuguruOoki/devpool/internal/ipc"
)

type previewView struct {
	Project  string `json:"project"`
	Name     string `json:"worktree_name"`
	JobID    int64  `json:"job_id"`
	Port     int    `json:"port"`
	URL      string `json:"url"`
	State    string `json:"state"`
	Pinned   bool   `json:"pinned"`
	Summary  string `json:"summary"`
	MemoryMB int64  `json:"memory_mb"`
}

// cmdPreview は開発サーバーをオンデマンドで起動する（既に動いていれば lease を足して URL を返す）。
func cmdPreview(args []string) int {
	f := parseFlags(args, []string{"pin", "unpin", "stop", "list", "all"}, nil)
	if f.err != nil {
		errorf("%v", f.err)
		return exitUsage
	}
	req, err := baseSubmit(f)
	if err != nil {
		errorf("%v", err)
		return exitUsage
	}
	req.Pin = f.b("pin")
	params := map[string]any{"submit": req, "all": f.b("all")}
	op := "preview.start"
	switch {
	case f.b("list"):
		op = "preview.list"
	case f.b("stop"):
		op = "preview.stop"
	case f.b("unpin"):
		op = "preview.unpin"
	case f.b("pin") && f.b("all"):
		op = "preview.pin"
	}
	if op == "preview.start" {
		return previewStart(params, f)
	}
	var out map[string]any
	if err := callReq(ipc.Request{Op: op, Params: mustJSON(params)}, &out); err != nil {
		errorf("%v", err)
		return remoteCode(err, exitInternal)
	}
	if f.b("json") {
		printJSON(out)
		return exitOK
	}
	if op == "preview.list" {
		items, _ := out["items"].([]any)
		if len(items) == 0 {
			fmt.Println("devpool が起動した preview はありません")
		}
		for _, it := range items {
			if m, ok := it.(map[string]any); ok {
				fmt.Println(m["summary"])
			}
		}
		return exitOK
	}
	fmt.Printf("%s: %v 件\n", op, out["count"])
	return exitOK
}

func previewStart(params map[string]any, f *flags) int {
	p := pathsOrDie()
	if err := ensureDaemon(p); err != nil {
		errorf("%v", err)
		return exitUnavailable
	}
	conn, err := ipc.Dial(p.Socket(), 3*time.Second)
	if err != nil {
		errorf("%v", err)
		return exitUnavailable
	}
	defer conn.Close()
	if err := conn.Send(ipc.Request{Op: "preview.start", Params: mustJSON(params), Version: ipc.ProtocolVersion}); err != nil {
		errorf("%v", err)
		return exitInternal
	}
	for {
		var ev ipc.Event
		if err := conn.Recv(&ev); err != nil {
			errorf("daemon との接続が切れました: %v", err)
			return exitInternal
		}
		switch ev.Type {
		case ipc.EvNotice:
			info(f.b("quiet"), "%s", ev.Message)
		case ipc.EvError:
			errorf("%s", ev.Message)
			if ev.Code != 0 {
				return ev.Code
			}
			return exitInternal
		case ipc.EvResult:
			var v previewView
			_ = json.Unmarshal(ev.Payload, &v)
			if f.b("json") {
				os.Stdout.Write(ev.Payload)
				fmt.Println()
			} else {
				fmt.Println(v.URL)
				info(f.b("quiet"), "preview: %s %s（job %d, port %d, %s）。使い終わったら devpool release", v.Project, v.Name, v.JobID, v.Port, v.State)
			}
			return exitOK
		}
	}
}

// cmdRelease は preview の lease を返す。利用者がいなくなった preview は idle 後に停止する。
func cmdRelease(args []string) int {
	f := parseFlags(args, []string{"all"}, nil)
	if f.err != nil {
		errorf("%v", f.err)
		return exitUsage
	}
	req, err := baseSubmit(f)
	if err != nil {
		errorf("%v", err)
		return exitUsage
	}
	var out map[string]any
	if err := callReq(ipc.Request{Op: "preview.release", Params: mustJSON(map[string]any{"submit": req, "all": f.b("all")})}, &out); err != nil {
		errorf("%v", err)
		return remoteCode(err, exitInternal)
	}
	if f.b("json") {
		printJSON(out)
	} else {
		fmt.Printf("利用を終了しました（%v 件）。最後の利用者が離れると自動管理サーバーは停止し、手動 preview は idle 後に停止します\n", out["count"])
	}
	return core.ExitOK
}

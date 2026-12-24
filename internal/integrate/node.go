package integrate

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/SuguruOoki/devpool/internal/shim"
)

func nodeLink(env Env) string { return filepath.Join(env.Home, ".local", "bin", "node") }

func statusNodeShim(env Env, rec *Record) (Status, error) {
	link := nodeLink(env)
	st := Status{Item: ItemNodeShim, File: link, Recorded: rec != nil}
	_, err := os.Lstat(link)
	if errors.Is(err, os.ErrNotExist) {
		if rec != nil {
			st.Drift = "記録されたリンクがありません"
		}
		return st, nil
	}
	if err != nil {
		return st, err
	}
	st.Exists = true
	target, e := os.Readlink(link)
	if rec != nil && rec.Created && rec.File == link && rec.LinkApplied == target && rec.DevpoolBin == target && e == nil {
		st.Applied = true
		st.Detail = "-> " + target
		if target != env.DevpoolBin {
			st.Drift = "リンク先の devpool が今回の実行ファイルと異なります"
		}
	} else if rec != nil {
		st.Drift = "リンクが適用時と異なります"
	} else {
		st.Detail = "既存の node を保持します"
	}
	return st, nil
}

// Never move or take ownership of an existing Node installation. A symlink
// into the stable CLI path keeps working across atomic binary upgrades.
func planNodeShim(env Env) (Plan, error) {
	st, err := StatusOf(env, ItemNodeShim)
	if err != nil {
		return Plan{}, err
	}
	pl := Plan{Item: ItemNodeShim, File: st.File, BeforeHash: "absent", HashScope: "link", DevpoolBin: env.DevpoolBin}
	if st.Applied && st.Drift == "" {
		pl.NoOp = true
		pl.BeforeHash = "owned"
		return pl, nil
	}
	if st.Exists || st.Recorded {
		return pl, errors.New("既存の node または以前の記録を保持します。devpool agent を利用できます")
	}
	pl.Diff = "+ " + env.display(st.File) + " -> " + env.display(env.DevpoolBin)
	pl.Notes = []string{"AI・登録プロジェクト・対象の開発サーバーがそろった時だけ管理します。通常の node は PATH 上の元の実行ファイルへ渡します。"}
	return pl, nil
}

func applyNodeShim(env Env, plan Plan) (Result, error) {
	link := nodeLink(env)
	res := Result{Item: ItemNodeShim, File: link}
	if plan.File != link || plan.DevpoolBin != env.DevpoolBin || env.DevpoolBin == link {
		return res, ErrChangedSincePlan
	}
	cur, err := planNodeShim(env)
	if err != nil {
		return res, fmt.Errorf("%w (%v)", ErrChangedSincePlan, err)
	}
	if cur.NoOp {
		res.Action = "already-applied"
		return res, nil
	}
	if plan.BeforeHash != cur.BeforeHash || plan.NoOp {
		return res, ErrChangedSincePlan
	}
	fi, err := os.Stat(env.DevpoolBin)
	if err != nil || !fi.Mode().IsRegular() || fi.Mode().Perm()&0111 == 0 {
		return res, errors.New("devpool 実行ファイルを確認できません")
	}
	if _, err = shim.ResolveReal("node", os.Getenv("PATH"), []string{filepath.Dir(link), filepath.Join(env.dataDir(), "shims")}, env.DevpoolBin); err != nil {
		return res, errors.New("PATH 上の元の node が見つからないためリンクを作りません")
	}
	if err = os.MkdirAll(filepath.Dir(link), 0700); err != nil {
		return res, err
	}
	if err = os.Symlink(env.DevpoolBin, link); err != nil {
		return res, err
	}
	rec := &Record{Item: ItemNodeShim, File: link, AppliedAt: env.now().UTC(), DevpoolBin: env.DevpoolBin, Created: true, LinkApplied: env.DevpoolBin}
	if err = updateManifest(env.dataDir(), func(m *Manifest) { m.Items[ItemNodeShim] = rec }); err != nil {
		if target, e := os.Readlink(link); e == nil && target == env.DevpoolBin {
			err = errors.Join(err, os.Remove(link))
		}
		return res, err
	}
	res.Action = "applied"
	return res, nil
}

func revertNodeShim(env Env, rec *Record) (Result, error) {
	st, err := statusNodeShim(env, rec)
	res := Result{Item: ItemNodeShim, File: st.File, Action: "nothing-to-revert"}
	if err != nil || rec == nil {
		return res, err
	}
	if st.Exists {
		if !st.Applied {
			res.Action = "drift-not-reverted"
			return res, errors.New("node が変更されたため維持しました")
		}
		if err = os.Remove(st.File); err != nil {
			return res, err
		}
		res.Action = "removed-created"
	}
	return res, updateManifest(env.dataDir(), func(m *Manifest) { delete(m.Items, ItemNodeShim) })
}

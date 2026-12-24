package integrate

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestConcurrentItemChangesKeepAllRecords(t *testing.T) {
	e := testEnv(t)
	e.Now = nil
	plans := make([]Plan, len(textFixtures))
	for i, fx := range textFixtures {
		put(t, filepath.Join(e.Home, fx.rel), readTestdata(t, fx.data), 0600)
		p, err := PlanItem(e, fx.item)
		if err != nil {
			t.Fatal(err)
		}
		plans[i] = p
	}
	if _, err := os.Stat(e.DataDir); !os.IsNotExist(err) {
		t.Fatal("plan wrote state")
	}
	for _, apply := range []bool{true, false} {
		errs := make(chan error, len(plans))
		for _, p := range plans {
			go func() {
				var err error
				if apply {
					_, err = ApplyItem(e, p)
				} else {
					_, err = RevertItem(e, p.Item)
				}
				errs <- err
			}()
		}
		for range plans {
			if err := <-errs; err != nil {
				t.Fatal(err)
			}
		}
		m, err := LoadManifest(e.DataDir)
		if err != nil {
			t.Fatal(err)
		}
		for _, fx := range textFixtures {
			if (m.Items[fx.item] != nil) != apply {
				t.Fatal("lost recovery record", fx.item)
			}
			if !apply && !bytes.Equal(mustRead(t, filepath.Join(e.Home, fx.rel)), readTestdata(t, fx.data)) {
				t.Fatal("did not restore exact bytes")
			}
		}
	}
}

func TestInvalidManifestStopsBeforeEditing(t *testing.T) {
	e := testEnv(t)
	fx := textFixtures[0]
	orig := readTestdata(t, fx.data)
	target := filepath.Join(e.Home, fx.rel)
	put(t, target, orig, 0600)
	p, err := PlanItem(e, fx.item)
	if err != nil {
		t.Fatal(err)
	}
	f := manifestPath(e.DataDir)
	for _, body := range []string{"{", "{}", "null", `{"version":99}`} {
		put(t, f, []byte(body), 0600)
		if _, err := ApplyItem(e, p); err == nil || !bytes.Equal(mustRead(t, target), orig) {
			t.Fatal("invalid manifest must leave config unchanged")
		}
	}
	if err := os.Remove(f); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, f); err != nil {
		t.Fatal(err)
	}
	if _, err := ApplyItem(e, p); err == nil || !bytes.Equal(mustRead(t, target), orig) {
		t.Fatal("accepted symlink")
	}
}

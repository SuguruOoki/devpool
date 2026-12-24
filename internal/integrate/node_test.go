package integrate

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestNodeShimDriftAndRevert(t *testing.T) {
	env := testEnv(t)
	put(t, env.DevpoolBin, []byte("#!/bin/sh\nexit 0\n"), 0700)
	tools := filepath.Join(env.Home, "tools")
	put(t, filepath.Join(tools, "node"), []byte("#!/bin/sh\nexit 0\n"), 0700)
	t.Setenv("PATH", tools)
	plan, err := PlanItem(env, ItemNodeShim)
	if err != nil || plan.NoOp {
		t.Fatal(err, plan)
	}
	link := nodeLink(env)
	if err := os.MkdirAll(filepath.Dir(link), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("preexisting", link); err != nil {
		t.Fatal(err)
	}
	if _, err = ApplyItem(env, plan); !errors.Is(err, ErrChangedSincePlan) {
		t.Fatal(err)
	}
	if v, _ := os.Readlink(link); v != "preexisting" {
		t.Fatal("stale plan replaced symlink")
	}
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", filepath.Dir(link))
	if _, err = ApplyItem(env, plan); err == nil {
		t.Fatal("installed with no underlying node")
	}
	t.Setenv("PATH", tools)
	if _, err = ApplyItem(env, plan); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("another", link); err != nil {
		t.Fatal(err)
	}
	if _, err := RevertItem(env, ItemNodeShim); err == nil {
		t.Fatal("revert ignored drift")
	}
	if v, _ := os.Readlink(link); v != "another" {
		t.Fatal("changed user's node")
	}
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if _, err := RevertItem(env, ItemNodeShim); err != nil {
		t.Fatal(err)
	}
	if st, err := StatusOf(env, ItemNodeShim); err != nil || st.Recorded || st.Applied {
		t.Fatal(st, err)
	}
}

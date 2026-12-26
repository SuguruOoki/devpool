package daemon

import "testing"

func TestSkipTargetOf(t *testing.T) {
	for _, tc := range []struct {
		argv []string
		want skipTarget
	}{
		{[]string{"git", "commit", "-m", "x"}, skipInCommit},
		{[]string{"/usr/bin/git", "-C", "/repo", "-c", "a=b", "commit"}, skipInCommit},
		{[]string{"git", "push"}, skipUnknown},
		{[]string{"git", "log", "commit"}, skipUnknown},
		{[]string{"/x/pnpm", "oxlint"}, skipCheck},
		{[]string{"tsc", "--noEmit"}, skipCheck},
		{[]string{"sh", "-c", "pnpm lint && ./deploy"}, skipUnknown},
		{nil, skipUnknown},
	} {
		if got := skipTargetOf(tc.argv); got != tc.want {
			t.Errorf("%v = %v, want %v", tc.argv, got, tc.want)
		}
	}
}

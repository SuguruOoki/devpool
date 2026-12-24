package redact

import (
	"net/url"
	"strings"
	"testing"
)

func TestArgs(t *testing.T) {
	cases := []struct {
		in   []string
		want string
	}{
		{[]string{"node", "--token=abc123", "x"}, "node --token=*** x"},
		{[]string{"cli", "--password", "hunter2", "--verbose"}, "cli --password *** --verbose"},
		{[]string{"env", "EXAMPLE_AUTH_TOKEN=dummy-value"}, "env EXAMPLE_AUTH_TOKEN=***"},
		{[]string{"psql", "postgres://" + url.UserPassword("user", "dummy").String() + "@localhost:5432/db"}, "psql postgres://user:" + "***@localhost:5432/db"},
		{[]string{"curl", "https://x.test/a?token=zzz&b=1"}, "curl https://x.test/a?token=***&b=1"},
		{[]string{"echo", "ghp_" + strings.Repeat("x", 32)}, "echo ***"},
		{[]string{"DATABASE_URL=postgres://db.example.invalid/d", "pnpm", "test"}, "DATABASE_URL=*** pnpm test"},
	}
	for _, c := range cases {
		got := strings.Join(Args(c.in), " ")
		if got != c.want {
			t.Errorf("Args(%v) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestSecretEnvName(t *testing.T) {
	if !IsSecretEnvName("EXAMPLE_AUTH_TOKEN") || !IsSecretEnvName("DATABASE_URL") {
		t.Fatal("expected secret")
	}
	if IsSecretEnvName("PATH") || IsSecretEnvName("HOME") {
		t.Fatal("unexpected secret")
	}
}

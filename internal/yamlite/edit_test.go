package yamlite

import "testing"

func TestSetNumber(t *testing.T) {
	for _, tc := range []struct{ name, in, want string }{
		{"new", "", "resources:\n  emergency_reserve_gb: 4.5\n"},
		{"no section", "# title\nother: [1, 2]", "# title\nother: [1, 2]\nresources:\n  emergency_reserve_gb: 4.5\n"},
		{"empty", "resources: # user", "resources: # user\n  emergency_reserve_gb: 4.5\n"},
		{"indent", "resources:\n    physical_memory_gb: auto\nextra: 2\n", "resources:\n    emergency_reserve_gb: 4.5\n    physical_memory_gb: auto\nextra: 2\n"},
		{"comments", "# header\r\nresources: # section\r\n    'emergency_reserve_gb':   3   # prev\r\n    custom: abc\r\nother: \"secret # tag\"\r\n", "# header\r\nresources: # section\r\n    'emergency_reserve_gb':   4.5   # prev\r\n    custom: abc\r\nother: \"secret # tag\"\r\n"},
		{"block", "other: |\n  resources:\n    emergency_reserve_gb: 2\nresources:\n  nested:\n    emergency_reserve_gb: 3\n  emergency_reserve_gb: 1", "other: |\n  resources:\n    emergency_reserve_gb: 2\nresources:\n  nested:\n    emergency_reserve_gb: 3\n  emergency_reserve_gb: 4.5"},
		{"inline", "resources: {physical_memory_gb: 24, emergency_reserve_gb: 2.25, x: ['#', 42]} # ok\n", "resources: {physical_memory_gb: 24, emergency_reserve_gb: 4.5, x: ['#', 42]} # ok\n"},
		{"inline empty", "resources: {}\n", "resources: {emergency_reserve_gb: 4.5}\n"},
		{"inline missing", "resources: {a: 1, b: 's'}\n", "resources: {emergency_reserve_gb: 4.5, a: 1, b: 's'}\n"},
		{"null", "resources: null\n", "resources: \n  emergency_reserve_gb: 4.5\n"},
		{"empty scalar", "resources:\n  emergency_reserve_gb: # hi\n", "resources:\n  emergency_reserve_gb: 4.5 # hi\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, err := SetNumber([]byte(tc.in), "resources", "emergency_reserve_gb", 4.5)
			if err != nil || string(b) != tc.want {
				t.Errorf("got %q (%v), want %q", b, err, tc.want)
			}
		})
	}
}

func TestSetNumberRejectAmbiguous(t *testing.T) {
	for _, s := range []string{"resources: 3", "resources: {x: 1, x: 2}", "resources:\n  x: [1,", "- resources: 1", "resources:\n  x: 1\n  x: 2"} {
		if _, err := SetNumber([]byte(s), "resources", "x", 4); err == nil {
			t.Errorf("should reject %q", s)
		}
	}
}

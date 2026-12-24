// Command devpool-plan evaluates one JSON snapshot on stdin. It never launches
// processes, changes a shared pool or reads any machine configuration.
package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/SuguruOoki/devpool"
)

var version = "devel"

const maxInput = 1 << 20
const help = `Usage: devpool-plan < snapshot.json
       devpool-plan --version

Plan one batch using the supplied now, host, optional config and requests.
Memory is in MiB. CPU busy is in thousandths. Times are RFC 3339.
Output is one JSON decision. No submitted command is executed.
Exit: 0 = planned (including waiting/rejection), 2 = invalid input, 1 = I/O error.
`

type snapshot struct {
	Now      time.Time         `json:"now"`
	Config   devpool.Config    `json:"config"`
	Host     devpool.Host      `json:"host"`
	Requests []devpool.Request `json:"requests"`
}

func main() { os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr)) }

// Reject ambiguous keys (the standard decoder accepts case variants and
// duplicate fields), nulls and deeply nested input before interpreting it.
func unique(d *json.Decoder, depth int) bool {
	if depth > 12 {
		return false
	}
	v, err := d.Token()
	if err != nil || v == nil {
		return false
	}
	delim, ok := v.(json.Delim)
	if !ok {
		return true
	}
	if delim != '{' && delim != '[' {
		return false
	}
	seen := map[string]bool{}
	for d.More() {
		if delim == '{' {
			k, err := d.Token()
			name, ok := k.(string)
			if err != nil || !ok || seen[strings.ToLower(name)] {
				return false
			}
			seen[strings.ToLower(name)] = true
		}
		if !unique(d, depth+1) {
			return false
		}
	}
	_, err = d.Token()
	return err == nil
}

func decode(b []byte, s *snapshot) bool {
	if len(b) > maxInput || !utf8.Valid(b) {
		return false
	}
	d := json.NewDecoder(bytes.NewReader(b))
	if !unique(d, 0) {
		return false
	}
	if _, err := d.Token(); err != io.EOF {
		return false
	}
	d = json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	if err := d.Decode(s); err != nil || s.Now.IsZero() || s.Host.ObservedAt.IsZero() || len(s.Requests) < 1 || len(s.Requests) > 4096 {
		return false
	}
	var raw struct {
		Host   map[string]json.RawMessage `json:"host"`
		Config struct {
			Conflicts [][]string `json:"conflicts"`
		} `json:"config"`
	}
	if json.Unmarshal(b, &raw) != nil {
		return false
	}
	for _, pair := range raw.Config.Conflicts {
		if len(pair) != 2 {
			return false
		}
	}
	for _, k := range []string{"observed_at", "physical_mib", "used_mib", "pressure"} {
		if raw.Host[k] == nil {
			return false
		}
	}
	return true
}

func run(args []string, in io.Reader, out, errout io.Writer) int {
	if len(args) > 0 {
		if len(args) == 1 {
			switch args[0] {
			case "--help", "-h":
				fmt.Fprint(out, help)
				return 0
			case "--version":
				fmt.Fprintln(out, "devpool-plan", version)
				return 0
			}
		}
		fmt.Fprint(errout, help)
		return 2
	}
	b, err := io.ReadAll(io.LimitReader(in, maxInput+1))
	if err != nil {
		fmt.Fprintln(errout, "input error")
		return 1
	}
	var s snapshot
	if !decode(b, &s) {
		fmt.Fprintln(errout, "invalid snapshot (required: now, host with observed_at, physical_mib, used_mib, pressure, and 1..4096 requests; limit 1 MiB)")
		return 2
	}
	p, err := devpool.New(s.Config)
	if err != nil {
		fmt.Fprintln(errout, "invalid config")
		return 2
	}
	tickets := make([]devpool.Ticket, len(s.Requests))
	for i, r := range s.Requests {
		t, err := p.Submit(s.Now, r)
		if err != nil {
			fmt.Fprintf(errout, "request %d: %v\n", i+1, err)
			return 2
		}
		tickets[i] = t
	}
	d, err := p.Schedule(s.Now, s.Host)
	if err != nil {
		fmt.Fprintln(errout, "invalid host sample or time")
		return 2
	}
	result := struct {
		Tickets []devpool.Ticket `json:"tickets"`
		devpool.Decision
	}{tickets, d}
	if json.NewEncoder(out).Encode(result) != nil {
		fmt.Fprintln(errout, "output error")
		return 1
	}
	return 0
}

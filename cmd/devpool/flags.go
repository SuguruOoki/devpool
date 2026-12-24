package main

import (
	"fmt"
	"strconv"
	"strings"
)

// flags は「位置引数の前後どこにでも書けるオプション」と「-- 以降の素通し引数」を扱う小さなパーサー。
type flags struct {
	bools  map[string]bool
	values map[string]string
	multi  map[string][]string
	pos    []string
	rest   []string // -- の後ろ
	hadDD  bool
	spec   map[string]bool // 名前 → 値を取るか
	err    error
}

func parseFlags(args []string, boolNames []string, valueNames []string) *flags {
	f := &flags{bools: map[string]bool{}, values: map[string]string{}, multi: map[string][]string{}, spec: map[string]bool{}}
	for _, n := range boolNames {
		f.spec[n] = false
	}
	for _, n := range valueNames {
		f.spec[n] = true
	}
	for _, n := range []string{"json", "async", "dry-run", "exclusive", "force", "no-queue", "human", "quiet", "help"} {
		if _, ok := f.spec[n]; !ok {
			f.spec[n] = false
		}
	}
	for _, n := range []string{"timeout", "priority", "mode"} {
		if _, ok := f.spec[n]; !ok {
			f.spec[n] = true
		}
	}
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			f.rest = append([]string{}, args[i+1:]...)
			f.hadDD = true
			break
		}
		if !strings.HasPrefix(a, "-") || a == "-" {
			f.pos = append(f.pos, a)
			continue
		}
		name := strings.TrimLeft(a, "-")
		val := ""
		hasVal := false
		if k, v, ok := strings.Cut(name, "="); ok {
			name, val, hasVal = k, v, true
		}
		if name == "h" {
			name = "help"
		}
		if name == "f" {
			name = "follow"
		}
		takes, known := f.spec[name]
		if !known {
			f.err = fmt.Errorf("不明なオプションです: %s", a)
			return f
		}
		if takes {
			if !hasVal {
				if i+1 >= len(args) {
					f.err = fmt.Errorf("%s には値が必要です", a)
					return f
				}
				i++
				val = args[i]
			}
			f.values[name] = val
			f.multi[name] = append(f.multi[name], val)
		} else {
			if hasVal {
				b, err := strconv.ParseBool(val)
				if err != nil {
					f.err = fmt.Errorf("%s の値は true / false です", a)
					return f
				}
				f.bools[name] = b
			} else {
				f.bools[name] = true
			}
		}
	}
	return f
}

func (f *flags) b(name string) bool        { return f.bools[name] }
func (f *flags) s(name string) string      { return f.values[name] }
func (f *flags) has(name string) bool      { _, ok := f.values[name]; return ok }
func (f *flags) list(name string) []string { return f.multi[name] }

func (f *flags) i(name string, def int) (int, error) {
	v, ok := f.values[name]
	if !ok {
		return def, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return 0, fmt.Errorf("--%s は整数で指定してください: %s", name, v)
	}
	return n, nil
}

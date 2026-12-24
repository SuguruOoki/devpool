package yamlite

import (
	"reflect"
	"sort"
	"strings"
)

// UnknownKeys は YAML のうち、out の型（JSON タグ付きの構造体）に対応するフィールドが
// 無いキーを "a.b.c" の形で返す。書き間違いの設定が黙って無視されるのを防ぐための点検用。
// map[string]T の下は任意のキーを受け付け、値の型だけを点検する。
func UnknownKeys(src []byte, out any) ([]string, error) {
	v, err := Parse(string(src))
	if err != nil {
		return nil, err
	}
	var keys []string
	walkUnknown(v, reflect.TypeOf(out), "", &keys)
	sort.Strings(keys)
	return keys, nil
}

func walkUnknown(v any, t reflect.Type, prefix string, out *[]string) {
	for t != nil && (t.Kind() == reflect.Pointer || t.Kind() == reflect.Interface) {
		if t.Kind() == reflect.Interface {
			return
		}
		t = t.Elem()
	}
	if t == nil {
		return
	}
	switch val := v.(type) {
	case map[string]any:
		switch t.Kind() {
		case reflect.Struct:
			fields := jsonFields(t)
			for k, child := range val {
				ft, ok := fields[k]
				if !ok {
					*out = append(*out, join(prefix, k))
					continue
				}
				walkUnknown(child, ft, join(prefix, k), out)
			}
		case reflect.Map:
			for k, child := range val {
				walkUnknown(child, t.Elem(), join(prefix, k), out)
			}
		}
	case []any:
		if t.Kind() == reflect.Slice || t.Kind() == reflect.Array {
			for _, child := range val {
				walkUnknown(child, t.Elem(), prefix+"[]", out)
			}
		}
	}
}

func join(prefix, k string) string {
	if prefix == "" {
		return k
	}
	return prefix + "." + k
}

// jsonFields は構造体の JSON 名 → 型（埋め込み構造体も展開）。
func jsonFields(t reflect.Type) map[string]reflect.Type {
	out := map[string]reflect.Type{}
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		tag := f.Tag.Get("json")
		name := strings.Split(tag, ",")[0]
		if name == "-" {
			continue
		}
		if f.Anonymous && name == "" {
			ft := f.Type
			if ft.Kind() == reflect.Pointer {
				ft = ft.Elem()
			}
			if ft.Kind() == reflect.Struct {
				for k, v := range jsonFields(ft) {
					out[k] = v
				}
				continue
			}
		}
		if !f.IsExported() {
			continue
		}
		if name == "" {
			name = f.Name
		}
		out[name] = f.Type
	}
	return out
}

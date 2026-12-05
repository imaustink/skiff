package plistutil

import (
	"strings"
	"testing"
)

func TestFromJSONAndFragment(t *testing.T) {
	cases := []struct{ json, typ, frag string }{
		{`"hi"`, "", "<string>hi</string>"},
		{`true`, "", "<true/>"},
		{`42`, "", "<integer>42</integer>"},
		{`2`, "real", "<real>2</real>"},
		{`1.5`, "", "<real>1.5</real>"},
		{`["a",1]`, "", "<array><string>a</string><integer>1</integer></array>"},
		{`"aGk="`, "data", "<data>aGk=</data>"},
		{`7`, "string", "<string>7</string>"},
	}
	for _, c := range cases {
		v, err := FromJSON([]byte(c.json), c.typ)
		if err != nil {
			t.Fatalf("%s: %v", c.json, err)
		}
		f, err := Fragment(v)
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Join(strings.Fields(f), ""); got != c.frag {
			t.Errorf("%s/%s: got %s want %s", c.json, c.typ, got, c.frag)
		}
	}
	if _, err := FromJSON([]byte(`null`), ""); err == nil {
		t.Error("null accepted")
	}
}

func TestEqualAcrossWidths(t *testing.T) {
	a, _ := FromJSON([]byte(`{"n":1,"l":[2]}`), "")
	b := map[string]any{"n": uint64(1), "l": []any{int32(2)}}
	if !Equal(a, b) {
		t.Fatal("int widths should compare equal")
	}
	if Equal(int64(1), true) {
		t.Fatal("1 and true are different values")
	}
}

func TestDecodeRoundTrip(t *testing.T) {
	b, err := Encode(map[string]any{"k": []any{"x"}})
	if err != nil {
		t.Fatal(err)
	}
	m, err := Decode(b)
	if err != nil || !Equal(m["k"], []any{"x"}) {
		t.Fatalf("%v %v", m, err)
	}
	if m, err := Decode(nil); err != nil || len(m) != 0 {
		t.Fatal("empty input")
	}
}

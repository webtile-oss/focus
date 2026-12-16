package harnesscan

import (
	"encoding/json"
	"testing"
)

func TestStripJSONC(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		src  string
		want string // compact JSON that the stripped text decodes to
	}{
		{name: "plain JSON", src: `{"a":1,"b":[1,2]}`, want: `{"a":1,"b":[1,2]}`},
		{name: "line comment", src: "{\n// note\n\"a\": 1 // trailing\n}", want: `{"a":1}`},
		{name: "block comment", src: `{/* c */"a": /* d */ 1}`, want: `{"a":1}`},
		{name: "multi-line block comment", src: "{\n/* one\n two */\n\"a\": 1}", want: `{"a":1}`},
		{name: "trailing commas", src: `{"a":[1,2,],"b":{"c":1,},}`, want: `{"a":[1,2],"b":{"c":1}}`},
		{name: "trailing comma before a comment", src: "{\"a\":[1,// x\n],\n}", want: `{"a":[1]}`},
		{name: "comment markers inside strings stay", src: `{"u":"http://x/y","p":"/* not */ // not"}`, want: `{"u":"http://x/y","p":"/* not */ // not"}`},
		{name: "escaped quote inside a string", src: `{"a":"say \"//hi\"", "b": 2,}`, want: `{"a":"say \"//hi\"","b":2}`},
		{name: "comma inside a string before a bracket", src: `{"a":",]"}`, want: `{"a":",]"}`},
		{name: "unterminated block comment", src: `{"a":1} /* open`, want: `{"a":1}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var got, want any
			if err := json.Unmarshal(stripJSONC([]byte(tt.src)), &got); err != nil {
				t.Fatalf("stripped text is not JSON: %v\n%s", err, stripJSONC([]byte(tt.src)))
			}
			if err := json.Unmarshal([]byte(tt.want), &want); err != nil {
				t.Fatal(err)
			}
			g, _ := json.Marshal(got)
			w, _ := json.Marshal(want)
			if string(g) != string(w) {
				t.Fatalf("stripJSONC(%q) decodes to %s, want %s", tt.src, g, w)
			}
		})
	}
}

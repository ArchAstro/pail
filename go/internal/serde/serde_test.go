package serde

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

type inner struct {
	Epoch uint64  `json:"epoch,omitempty"`
	Name  *string `json:"name"`
}

type doc struct {
	ID   string             `json:"id"`
	N    uint32             `json:"n,omitempty"`
	List []string           `json:"list,omitempty"`
	Map  map[string]uint64  `json:"map,omitempty"`
	Pair *[2]uint64         `json:"pair"`
	Raw  json.RawMessage    `json:"raw,omitempty"`
	Sub  map[string]*inner  `json:"sub,omitempty"`
	Docs []map[string]inner `json:"docs,omitempty"`
	inner
}

func TestUnmarshal(t *testing.T) {
	name := "x\n \U0001F600\"/"
	for in, want := range map[string]doc{
		`{"id":"a"}`: {ID: "a"},
		" { \"id\" : \"a\" , \"ID\" : 3 , \"other\" : [ { \"a\\\"\" : \"]\" } , 1 ] , \"n\" : 4294967295 } ": {ID: "a", N: 4294967295},
		`{"x":"a,\"}]","id":"a","y":["s","t"],"raw":"r","z":""}`:                                             {ID: "a", Raw: json.RawMessage(`"r"`)},
		`{"x":"\ud800","id":"a"}`:                                {ID: "a"}, // ignored, so not decoded: as serde does
		`{"id":"a","x":1,"x":2}`:                                 {ID: "a"},
		`{"id":"a","epoch":18446744073709551615,"name":null}`:    {ID: "a", inner: inner{Epoch: 1<<64 - 1}},
		`{"id":"","name":"x\n 😀\"\/"}`:                           {inner: inner{Name: &name}},
		`{"id":"a","list":[],"map":{},"pair":null}`:              {ID: "a", List: []string{}, Map: map[string]uint64{}},
		`{"id":"a","map":{"k":1,"k":2},"pair":[3,4]}`:            {ID: "a", Map: map[string]uint64{"k": 2}, Pair: &[2]uint64{3, 4}},
		`{"id":"a","raw": [1, {"b": "}"}] ,"sub":{"s":null}}`:    {ID: "a", Raw: json.RawMessage(`[1, {"b": "}"}]`), Sub: map[string]*inner{"s": nil}},
		`{"raw":12,"docs":[{"a":{"epoch":1}},{}],"id":"\u0000"}`: {ID: "\x00", Raw: json.RawMessage("12"), Docs: []map[string]inner{{"a": {Epoch: 1}}, {}}},
	} {
		var got doc
		if err := Unmarshal([]byte(in), &got); err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %+v %v", in, got, err)
		}
	}
}

// What serde refuses and encoding/json reads as something else.
func TestUnmarshalRefuses(t *testing.T) {
	for in, why := range map[string]string{
		`{"ID":"a"}`:                        "missing field `id`",
		`{"id":null}`:                       "expected a string",
		`{"id":"a","id":"b"}`:               "duplicate field `id`",
		`{"id":"a","epoch":1,"epoch":1}`:    "duplicate field `epoch`",
		`{"id":"a","n":null}`:               "unsigned integer",
		`{"id":"a","n":4294967296}`:         "unsigned integer",
		`{"id":"a","n":1.0}`:                "unsigned integer",
		`{"id":"a","n":-0}`:                 "unsigned integer",
		`{"id":"a","epoch":1e2}`:            "unsigned integer",
		`{"id":"a","list":null}`:            "expected '['",
		`{"id":"a","list":["a",null]}`:      "expected a string",
		`{"id":"a","map":{"k":null}}`:       "unsigned integer",
		`{"id":"a","pair":[1]}`:             "expected 2 elements",
		`{"id":"a","pair":[1,2,3]}`:         "expected 2 elements",
		"{\"id\":\"\xff\"}":                 "not valid UTF-8",
		`{"id":"\ud800"}`:                   "lone surrogate",
		`{"id":"\ud800A"}`:                  "lone surrogate",
		`{"id":"\udc00\ud800"}`:             "lone surrogate",
		`{"id":"a"} {}`:                     "after top-level value",
		`{"id":"a",}`:                       "invalid character",
		``:                                  "unexpected end",
		`null`:                              "expected '{'",
		`["a"]`:                             "expected '{'",
		`{"id":"a","sub":{"s":{"name":1}}}`: "sub: \"s\": name: expected a string",
	} {
		var got doc
		if err := Unmarshal([]byte(in), &got); err == nil || !strings.Contains(err.Error(), why) {
			t.Errorf("%s: %v, want %s", in, err, why)
		}
	}
}

// Whatever encoding/json accepts is read without a panic, and nothing else is accepted.
func FuzzUnmarshal(f *testing.F) {
	f.Add([]byte(`{"id":"a😀","list":["b"],"map":{"k":1},"pair":[1,2],"raw":[{}],"sub":{"s":{"epoch":1}}}`))
	f.Add([]byte(` {"id" : "", "x" : [ "]" , {"\\":-1.5e3} ] }`))
	f.Fuzz(func(t *testing.T, data []byte) {
		var got, std doc
		if Unmarshal(data, &got) == nil && json.Unmarshal(data, &std) != nil {
			t.Fatalf("accepted %q", data)
		}
	})
}

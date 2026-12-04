package application

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestResolveJSONPointerUsesStrictArrayIndexGrammar(t *testing.T) {
	data := []byte(`{"items":["zero","one"],"+1":"object-plus","-0":"object-minus","01":"object-leading"}`)
	for _, pointer := range []string{"/items/+1", "/items/-0", "/items/01", "/items/" + strings.Repeat("9", 100)} {
		if _, err := ResolveJSONPointer(data, pointer); err == nil {
			t.Fatalf("accepted invalid array index %q", pointer)
		}
	}
	for pointer, want := range map[string]string{
		"/+1": "object-plus", "/-0": "object-minus", "/01": "object-leading", "/items/1": "one",
	} {
		got, err := ResolveJSONPointer(data, pointer)
		if err != nil || got != want {
			t.Fatalf("pointer=%q got=%#v err=%v want=%q", pointer, got, err, want)
		}
	}
}

func TestSelectJSONRunesReusesPredecodedUnicode(t *testing.T) {
	runes := []rune("a🐱бв")
	got, continuation, err := SelectJSONRunes(runes, "/text", 1, 2)
	if err != nil || got != "🐱б" || continuation["next_char_offset"] != 3 {
		t.Fatalf("got=%#v continuation=%#v err=%v", got, continuation, err)
	}
}

func TestSelectJSONValuePreservesLargeNumbersAndContinuation(t *testing.T) {
	resolved, err := ResolveJSONPointer([]byte(`{"items":[9007199254740993,2,3]}`), "/items")
	if err != nil {
		t.Fatal(err)
	}
	got, continuation, err := SelectJSONValue(resolved, "/items", 1, 1, false)
	if err != nil {
		t.Fatal(err)
	}
	items := got.([]any)
	if len(items) != 1 || items[0] != json.Number("2") || continuation["next_offset"] != 2 || continuation["total"] != 3 {
		t.Fatalf("got=%#v continuation=%#v", got, continuation)
	}
}

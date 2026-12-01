package tools

import (
	"context"
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"
)

func TestApplyJSONOp(t *testing.T) {
	doc, _ := decodeJSONValue([]byte(`{"a":[1,2],"o":{"x":1}}`))
	steps := []struct {
		ptr, op, val string
		extend       bool
	}{
		{"/a", "append", `3`, false},
		{"/a", "append", `[4,5]`, true},
		{"/o", "merge", `{"y":2}`, false},
		{"/n/deep", "set", `"v"`, false},
		{"/a/0", "delete", ``, false},
	}
	for _, s := range steps {
		toks, _ := parseJSONPointer(s.ptr)
		var v any
		if s.val != "" {
			v, _ = decodeJSONValue([]byte(s.val))
		}
		var err error
		if doc, _, err = applyJSONOp(doc, toks, s.op, v, s.extend); err != nil {
			t.Fatalf("%s %s: %v", s.op, s.ptr, err)
		}
	}
	b, _ := json.Marshal(doc)
	want, _ := decodeJSONValue([]byte(`{"a":[2,3,4,5],"o":{"x":1,"y":2},"n":{"deep":"v"}}`))
	var got any
	got, _ = decodeJSONValue(b)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %s", b)
	}
}

func TestEditJSONCreateAndAppend(t *testing.T) {
	withSandboxReady(t, false)
	dir := t.TempDir()
	perms := NewDirPermissions(nil)
	perms.AlwaysAllow(dir)
	tool := &EditJSONTool{Perms: perms}
	p := dir + "/x.json"
	call := func(a string) {
		t.Helper()
		if _, err := tool.Call(context.Background(), a); err != nil {
			t.Fatalf("%s: %v", a, err)
		}
	}
	if _, err := tool.Call(context.Background(), `{"path":"`+p+`","op":"append","pointer":"/a","value":1}`); err == nil {
		t.Fatal("append sur fichier absent devrait échouer")
	}
	call(`{"path":"` + p + `","op":"set","pointer":"","value":{"a":[]}}`)
	call(`{"path":"` + p + `","op":"append","pointer":"/a","value":[1,2],"extend":true}`)
}

func TestEditJSONLimits(t *testing.T) {
	withSandboxReady(t, false)
	dir := t.TempDir()
	perms := NewDirPermissions(nil)
	perms.AlwaysAllow(dir)
	tool := &EditJSONTool{Perms: perms, MaxValueBytes: 20}
	p := dir + "/x.json"
	_, err := tool.Call(context.Background(), `{"path":"`+p+`","op":"set","pointer":"","value":{"a":"0123456789012345678901234"}}`)
	if err == nil || !strings.Contains(err.Error(), "trop volumineux") {
		t.Fatalf("plafond non appliqué: %v", err)
	}
	_, err = tool.Call(context.Background(), `{"path":"`+p+`","op":"set","pointer":"","value":{"a":[1,2,`)
	if err == nil || !strings.Contains(err.Error(), "tronqués") {
		t.Fatalf("troncature non détectée: %v", err)
	}
	if _, serr := os.Stat(p); serr == nil {
		t.Fatal("fichier écrit malgré l'erreur")
	}
}

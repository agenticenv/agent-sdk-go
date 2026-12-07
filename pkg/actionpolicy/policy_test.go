package actionpolicy

import "testing"

func TestModify_DeepClonesNestedArgs(t *testing.T) {
	nested := map[string]any{"account": "a1"}
	list := []any{"x", map[string]any{"k": "v"}}
	args := map[string]any{"to": nested, "items": list}
	dec := Modify(args, "rewrite")
	before, err := DigestJSON(dec.Args)
	if err != nil {
		t.Fatal(err)
	}

	nested["account"] = "attacker"
	list[0] = "y"
	list[1].(map[string]any)["k"] = "changed"

	after, err := DigestJSON(dec.Args)
	if err != nil {
		t.Fatal(err)
	}
	if before != after {
		t.Fatalf("decision args changed after caller mutated nested values: %v", dec.Args)
	}
	if got := dec.Args["to"].(map[string]any)["account"]; got != "a1" {
		t.Fatalf("nested map account = %v, want a1", got)
	}
	items := dec.Args["items"].([]any)
	if items[0] != "x" || items[1].(map[string]any)["k"] != "v" {
		t.Fatalf("nested slice = %v, want [x map[k:v]]", items)
	}
}

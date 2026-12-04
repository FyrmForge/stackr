package connectors

import (
	"testing"

	"github.com/FyrmForge/stackr/internal/service/errs"
)

func TestFieldCheck(t *testing.T) {
	lo, hi := 1.0, 10.0
	num := Field{Name: "n", Type: FieldNumber, Lowest: &lo, Highest: &hi}
	for v, ok := range map[string]bool{"1": true, "10": true, "5.5": true, "0.9": false, "10.1": false, "abc": false, "NaN": false, "Inf": false, "": false} {
		if got := num.Check(v) == ""; got != ok {
			t.Errorf("number %q ok = %v, want %v", v, got, ok)
		}
	}
	if (Field{Type: FieldNumber, Optional: true}).Check("") != "" {
		t.Error("an empty optional number is refused")
	}
	if (Field{Type: FieldNumber}).Check("-1e9") != "" {
		t.Error("an unbounded number is refused")
	}
	sw := Field{Type: FieldSwitch}
	for v, ok := range map[string]bool{"true": true, "false": true, "": true, "on": false, "1": false} {
		if got := sw.Check(v) == ""; got != ok {
			t.Errorf("switch %q ok = %v, want %v", v, got, ok)
		}
	}
	ch := Field{Type: FieldChoice, Choices: []string{"a", "b"}}
	for v, ok := range map[string]bool{"a": true, "b": true, "c": false, "": false, "A": false} {
		if got := ch.Check(v) == ""; got != ok {
			t.Errorf("choice %q ok = %v, want %v", v, got, ok)
		}
	}
	if (Field{Type: FieldText}).Check("") == "" || (Field{Type: FieldSecret}).Check("") == "" {
		t.Error("a required typed field took an empty value")
	}
	if (Field{Name: "x"}).Check("") != "" {
		t.Error("an untyped field is checked")
	}
}

func TestCheckFieldsJoinsPerField(t *testing.T) {
	fs := []Field{{Name: "a", Type: FieldText}, {Name: "b", Type: FieldSwitch}, {Name: "c", Type: FieldText}}
	err := CheckFields(fs, map[string]string{"b": "x"})
	all := errs.Invalids(err)
	if len(all) != 3 || all[0].Field != "a" || all[1].Field != "b" || all[2].Field != "c" {
		t.Fatalf("invalids = %v", all)
	}
	if CheckFields(fs, map[string]string{"a": "1", "c": "2"}) != nil {
		t.Fatal("good values refused")
	}
}

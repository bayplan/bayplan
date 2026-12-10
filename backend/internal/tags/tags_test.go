package tags

import (
	"errors"
	"strings"
	"testing"
)

func TestNormalize(t *testing.T) {
	got, err := Normalize([]Tag{{Key: " Env ", Value: "Prod"}, {Key: "critical"}, {Key: "example.com/team", Value: "payments"}})
	if err != nil {
		t.Fatal(err)
	}
	want := []Tag{{Key: "critical"}, {Key: "env", Value: "Prod"}, {Key: "example.com/team", Value: "payments"}}
	if !Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}

	bad := [][]Tag{
		{{Key: ""}},
		{{Key: "with space"}},
		{{Key: "a=b"}},
		{{Key: "-lead"}},
		{{Key: strings.Repeat("a", 64)}},
		{{Key: "env", Value: "two words"}},
		{{Key: "env", Value: "a,b"}},
		{{Key: "env", Value: "x"}, {Key: "ENV", Value: "y"}}, // duplicate after lowercasing
		{{Key: "/name"}},
	}
	for _, in := range bad {
		if _, err := Normalize(in); !errors.Is(err, ErrInvalid) {
			t.Errorf("Normalize(%v): want ErrInvalid, got %v", in, err)
		}
	}

	many := make([]Tag, MaxPerTarget+1)
	for i := range many {
		many[i] = Tag{Key: "k" + strings.Repeat("x", i)}
	}
	if _, err := Normalize(many); !errors.Is(err, ErrInvalid) {
		t.Errorf("more than MaxPerTarget: want ErrInvalid, got %v", err)
	}
}

func TestSelector(t *testing.T) {
	ts := []Tag{{Key: "env", Value: "prod"}, {Key: "critical"}}
	cases := []struct {
		sel  string
		want bool
	}{
		{"", true},
		{"env=prod", true},
		{"ENV=prod", true},
		{"env=dev", false},
		{"critical", true},
		{"team", false},
		{"!team", true},
		{"!critical", false},
		{"env!=dev", true},
		{"env!=prod", false},
		{"team!=payments", true}, // absent key satisfies !=, like Kubernetes
		{"env=prod, critical", true},
		{"env=prod,team", false},
	}
	for _, c := range cases {
		sel, err := ParseSelector(c.sel)
		if err != nil {
			t.Fatalf("ParseSelector(%q): %v", c.sel, err)
		}
		if got := sel.Matches(ts); got != c.want {
			t.Errorf("%q.Matches = %v, want %v", c.sel, got, c.want)
		}
	}
	for _, s := range []string{"a b", "=x", "env=a b", "!"} {
		if _, err := ParseSelector(s); err == nil {
			t.Errorf("ParseSelector(%q): want error", s)
		}
	}
}

// The current set may come from the database in another collation's order:
// the conflict check compares sets, not positions.
func TestCheckExpectedIgnoresDBOrder(t *testing.T) {
	current := []Tag{{Key: "approver"}, {Key: "app-version", Value: "2"}} // en_US-like order
	sortByKey(current)
	expected := []Tag{{Key: "app-version", Value: "2"}, {Key: "approver"}}
	if err := checkExpected(&expected, current); err != nil {
		t.Fatalf("same set in another order: %v", err)
	}
	other := []Tag{{Key: "approver"}}
	if err := checkExpected(&other, current); !errors.Is(err, ErrConflict) {
		t.Fatalf("different set: want ErrConflict, got %v", err)
	}
	if err := checkExpected(nil, current); err != nil {
		t.Fatalf("no expected set: %v", err)
	}
}

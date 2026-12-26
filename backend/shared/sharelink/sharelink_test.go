package sharelink

import "testing"

func TestNewTokenShapeAndUniqueness(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 100; i++ {
		tok, err := NewToken()
		if err != nil {
			t.Fatal(err)
		}
		if !tokenPattern.MatchString(tok) {
			t.Fatalf("unexpected token shape: %q", tok)
		}
		if seen[tok] {
			t.Fatalf("duplicate token: %q", tok)
		}
		seen[tok] = true
	}
}

func TestMatches(t *testing.T) {
	tok, _ := NewToken()
	other, _ := NewToken()
	empty := ""
	cases := []struct {
		name   string
		stored *string
		given  string
		want   bool
	}{
		{"match", &tok, tok, true},
		{"different", &tok, other, false},
		{"no stored", nil, tok, false},
		{"empty stored", &empty, "", false},
		{"empty given", &tok, "", false},
		{"bad shape", &tok, tok + "x", false},
	}
	for _, c := range cases {
		if got := Matches(c.stored, c.given); got != c.want {
			t.Errorf("%s: got %v want %v", c.name, got, c.want)
		}
	}
}

func TestNextToken(t *testing.T) {
	yes, no := true, false
	cur := "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"

	if got, _ := NextToken(&cur, Request{Private: &no}); got != nil {
		t.Errorf("private=false should clear token, got %v", *got)
	}
	if got, _ := NextToken(&cur, Request{}); got != nil {
		t.Errorf("private=nil should clear token")
	}
	if got, _ := NextToken(&cur, Request{Private: &yes}); got == nil || *got != cur {
		t.Errorf("private=true should keep current token")
	}
	if got, _ := NextToken(&cur, Request{Private: &yes, Regenerate: true}); got == nil || *got == cur {
		t.Errorf("regenerate should make a new token")
	}
	if got, _ := NextToken(nil, Request{Private: &yes}); got == nil || !tokenPattern.MatchString(*got) {
		t.Errorf("private=true without token should make one")
	}
}

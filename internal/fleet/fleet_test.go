package fleet

import (
	"strings"
	"testing"
)

func TestJoinCode(t *testing.T) {
	pin43 := strings.Repeat("p", 43)
	tok, pin, err := ParseJoinCode(JoinCode("secret_-1", pin43))
	if err != nil || tok != "secret_-1" || pin != pin43 {
		t.Errorf("round trip: %q %q %v", tok, pin, err)
	}
	if tok, pin, err := ParseJoinCode(JoinCode("secret", "")); err != nil || tok != "secret" || pin != "" {
		t.Errorf("no pin: %q %q %v", tok, pin, err)
	}
	for _, bad := range []string{"", "secret", "nj1.", "nj2.a.b", "nj1.a.b.c", "nj1.a." + pin43[:30]} {
		if _, _, err := ParseJoinCode(bad); err == nil {
			t.Errorf("%q must be refused", bad)
		}
	}
}

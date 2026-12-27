package providers

import (
	"bytes"
	"fmt"
	"log/slog"
	"strings"
	"testing"
)

// Re-review of #294, finding B: a Secret held in an unexported field, where
// fmt reaches it by reflection and calls none of its methods, still shows
// nothing of itself: its value is behind a pointer, which reflection prints
// as an address.
func TestASecretInAnUnexportedFieldShowsNothing(t *testing.T) {
	const value = "1//0refresh-quokka-88"
	type inner struct{ k Secret }
	type outer struct {
		k  Secret
		ks []Secret
		in inner
		p  *Secret
	}
	s := NewSecret(value)
	v := outer{k: s, ks: []Secret{s}, in: inner{k: s}, p: &s}
	var logs bytes.Buffer
	slog.New(slog.NewTextHandler(&logs, nil)).Info("x", "v", v, "p", &v)
	slog.New(slog.NewJSONHandler(&logs, nil)).Info("y", "v", v)
	// JSON never reaches an unexported field; slog's JSON handler above
	// writes the struct as {}.
	all := logs.String()
	for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q", "%x", "%d"} {
		all += fmt.Sprintf(verb, v) + fmt.Sprintf(verb, &v)
	}
	if strings.Contains(all, value) || strings.Contains(all, fmt.Sprintf("%x", value)) || strings.Contains(all, "quokka") {
		t.Fatalf("shown: %s", all)
	}
	if s.Reveal() != value || !(Secret{}).IsZero() || NewSecret("").Reveal() != "" || !NewSecret("").IsZero() {
		t.Fatal("Reveal and IsZero")
	}
	if !s.Equal(NewSecret(value)) || s.Equal(NewSecret("other")) || !(Secret{}).Equal(NewSecret("")) {
		t.Fatal("Equal compares the values")
	}
}

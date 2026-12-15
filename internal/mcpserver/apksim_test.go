package mcpserver

import (
	"strings"
	"testing"
)

// The targets tool passes an apksim row's profile and limitations through
// as the server wrote them, so an agent reads them before it claims one.
func TestTargetsPassesProfileAndLimitations(t *testing.T) {
	row := `[{"id":"apksim:pixel","kind":"apksim","profile":"tablet","limitations":["android17Only","noVideo"],"available":true}]`
	f := targetsFake(row)
	cs, stop := connect(t, f)
	defer stop()
	res := call(t, cs, "targets", nil)
	if res.IsError {
		t.Fatalf("targets: %s", text(res))
	}
	got := text(res)
	for _, want := range []string{`"profile":"tablet"`, `"limitations":["android17Only","noVideo"]`} {
		if !strings.Contains(got, want) {
			t.Errorf("targets = %s, want %s", got, want)
		}
	}
}

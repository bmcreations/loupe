package httpapi

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func TestATapWhoseExpectHoldsThePointIsSent(t *testing.T) {
	s, ft := matchServer(t, signInScreen())
	rec := postInput(s, "dev1", `{"action":"tap","x":540,"y":600,"expect":{"text":"Sign in"}}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	if len(ft.taps) != 1 || ft.taps[0] != [2]int{540, 600} {
		t.Fatalf("taps = %v; want one at 540,600", ft.taps)
	}
}

// An expect is a check on the point, not a pick: two nodes it names are
// not ambiguous when one of them holds the point.
func TestAnExpectThatNamesSeveralNodesPassesWhenOneHoldsThePoint(t *testing.T) {
	s, ft := matchServer(t, signInScreen())
	rec := postInput(s, "dev1", `{"action":"tap","x":980,"y":2250,"expect":{"text":"Help"}}`)
	if rec.Code != http.StatusOK || len(ft.taps) != 1 {
		t.Fatalf("status %d taps %v: %s", rec.Code, ft.taps, rec.Body.String())
	}
}

func TestAMismatchedExpectTouchesNothingAndNamesWhatIsThere(t *testing.T) {
	s, ft := matchServer(t, signInScreen())
	rec := postInput(s, "dev1", `{"action":"tap","x":540,"y":600,"expect":{"text":"Help"}}`)
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d; want 409: %s", rec.Code, rec.Body.String())
	}
	var body ErrorResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Code != ErrCodeExpectMismatch || body.At == nil || body.At.Text != "Sign in" {
		t.Fatalf("body = %s; want expectMismatch at the Sign in node", rec.Body.String())
	}
	if len(ft.taps) != 0 || ft.inspects != 1 {
		t.Fatalf("taps %v inspects %d; want none and one look", ft.taps, ft.inspects)
	}
}

// An iOS app's root carries the app's name and holds every point, so a
// refusal where only the root is there must not name it as if it matched.
func TestAMismatchWhereOnlyTheRootIsThereSaysSo(t *testing.T) {
	ui := signInScreen()
	ui.Root.Class, ui.Root.Text = "Application", "Help"
	s, ft := matchServer(t, ui)
	rec := postInput(s, "dev1", `{"action":"tap","x":540,"y":1500,"expect":{"text":"Help"}}`)
	if rec.Code != http.StatusConflict || len(ft.taps) != 0 {
		t.Fatalf("status %d taps %v; want 409 and none: %s", rec.Code, ft.taps, rec.Body.String())
	}
	var body ErrorResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.At == nil || body.At.Class != "Application" || !strings.HasSuffix(body.Error, "; only the screen's root is there") {
		t.Fatalf("body = %s; want the root in at and a message that says only the root is there", rec.Body.String())
	}
}

func TestAnExpectWaitsForItsNodeToReachThePoint(t *testing.T) {
	s, ft := matchServer(t, emptyScreen(), emptyScreen(), signInScreen())
	rec := postInput(s, "dev1", `{"action":"tap","x":540,"y":600,"expect":{"text":"Sign in","waitMs":3000}}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	if ft.inspects < 3 || len(ft.taps) != 1 {
		t.Fatalf("inspects %d taps %v; want three looks or more, then one tap", ft.inspects, ft.taps)
	}
}

func TestAnExpectIsRejectedWhereItDoesNotBelong(t *testing.T) {
	s, ft := matchServer(t, signInScreen())
	for _, body := range []string{
		`{"action":"swipe","x":1,"y":2,"x2":3,"y2":4,"expect":{"text":"Sign in"}}`,
		`{"action":"tap","match":{"text":"Sign in"},"expect":{"text":"Sign in"}}`,
		`{"action":"tap","x":540,"y":600,"expect":{}}`,
		`{"action":"tap","x":540,"y":600,"expect":{"text":"Help","index":0}}`,
		`{"action":"tap","x":540,"y":600,"expect":{"text":"Sign in","waitMs":999999}}`,
	} {
		if rec := postInput(s, "dev1", body); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: status %d; want 400: %s", body, rec.Code, rec.Body.String())
		}
	}
	if len(ft.taps) != 0 {
		t.Fatalf("taps = %v", ft.taps)
	}
}

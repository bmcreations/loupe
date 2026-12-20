package httpapi

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"
)

// The icon sendIconsScreen("Send") draws is at 900,100 to 1000,200: its
// centre is 950,150.

func waitAnswer(t *testing.T, body string, s *Server) (int, InputResponse) {
	t.Helper()
	rec := postInput(s, "dev1", body)
	var resp InputResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	return rec.Code, resp
}

// Tapping an icon whose label is only its content-desc, then waiting for
// that label, must not pass on the icon: it is the screen being left.
func TestAWaitAfterTappingADescIconLooksPastIt(t *testing.T) {
	outgoing := sendIconsScreen("Send")
	s, ft := matchServer(t, outgoing, outgoing, sendButtonScreen())
	if code, _ := waitAnswer(t, `{"action":"tap","match":{"text":"Send"}}`, s); code != http.StatusOK {
		t.Fatalf("tap status = %d", code)
	}
	before := ft.inspects
	code, resp := waitAnswer(t, `{"action":"wait","match":{"text":"Send","waitMs":2000}}`, s)
	if code != http.StatusOK || resp.Matched == nil || resp.Matched.Text != "Send" || resp.Matched.Desc != "" {
		t.Fatalf("status %d, matched %+v; want the Send button, found by its text", code, resp.Matched)
	}
	if looks := ft.inspects - before; looks < 2 {
		t.Fatalf("wait looked %d times; want past the icon, so the second dump or later", looks)
	}
}

// The hold gives way at the deadline: a control that only ever carries its
// label in its description is answered, never a 404 caused by the hold.
func TestAWaitHeldOnTheTappedDescNodeAnswersWithItAtItsDeadline(t *testing.T) {
	s, _ := matchServer(t, sendIconsScreen("Send"))
	if code, _ := waitAnswer(t, `{"action":"tap","match":{"text":"Send"}}`, s); code != http.StatusOK {
		t.Fatalf("tap status = %d", code)
	}
	began := time.Now()
	code, resp := waitAnswer(t, `{"action":"wait","match":{"text":"Send","waitMs":200}}`, s)
	if code != http.StatusOK || resp.Matched == nil || resp.Matched.Desc != "Send" {
		t.Fatalf("status %d, matched %+v; want the icon, answered at the deadline", code, resp.Matched)
	}
	if took := time.Since(began); took < 150*time.Millisecond || took > time.Second {
		t.Fatalf("took %v; want about the 200ms waitMs", took)
	}
}

func TestAWaitHeldOnTheTappedDescNodeAnswersWhenTheHoldEnds(t *testing.T) {
	s, ft := matchServer(t, sendIconsScreen("Send"))
	s.inputs.touchTap("dev1", time.Now().Add(-(tappedDescHold - 100*time.Millisecond)), 950, 150)
	began := time.Now()
	code, resp := waitAnswer(t, `{"action":"wait","match":{"text":"Send","waitMs":2000}}`, s)
	if code != http.StatusOK || resp.Matched == nil || resp.Matched.Desc != "Send" {
		t.Fatalf("status %d, matched %+v; want the icon once the hold ended", code, resp.Matched)
	}
	if took := time.Since(began); took > time.Second {
		t.Fatalf("took %v after %d looks; want well before the 2s deadline", took, ft.inspects)
	}
	if ft.inspects < 2 {
		t.Fatalf("inspects = %d; want the hit held on the first look", ft.inspects)
	}
}

func TestAWaitOnADescNodeAwayFromTheLastTapAnswersOnTheFirstLook(t *testing.T) {
	s, ft := matchServer(t, sendIconsScreen("Send"))
	s.inputs.touchTap("dev1", time.Now(), 10, 10)
	code, resp := waitAnswer(t, `{"action":"wait","match":{"text":"Send","waitMs":2000}}`, s)
	if code != http.StatusOK || resp.Matched == nil || resp.Matched.Desc != "Send" || ft.inspects != 1 {
		t.Fatalf("status %d after %d looks, matched %+v; want the icon on the first look", code, ft.inspects, resp.Matched)
	}
}

func TestAWaitAfterANonTapInputIsNotHeld(t *testing.T) {
	s, ft := matchServer(t, sendIconsScreen("Send"))
	s.inputs.touchTap("dev1", time.Now(), 950, 150)
	s.inputs.touch("dev1", time.Now())
	code, resp := waitAnswer(t, `{"action":"wait","match":{"text":"Send","waitMs":2000}}`, s)
	if code != http.StatusOK || resp.Matched == nil || ft.inspects != 1 {
		t.Fatalf("status %d after %d looks; want one look", code, ft.inspects)
	}
}

// A tap acts on the node, so the hold does not apply: it waits for the
// screen to settle, as it always has, and no longer.
func TestATapOnTheTappedDescNodeIsNotHeld(t *testing.T) {
	s, ft := matchServer(t, sendIconsScreen("Send"))
	if code, _ := waitAnswer(t, `{"action":"tap","match":{"text":"Send"}}`, s); code != http.StatusOK {
		t.Fatalf("first tap status = %d", code)
	}
	before := ft.inspects
	if code, _ := waitAnswer(t, `{"action":"tap","match":{"text":"Send"}}`, s); code != http.StatusOK {
		t.Fatalf("second tap status = %d", code)
	}
	if looks := ft.inspects - before; looks >= 10 {
		t.Fatalf("second tap took %d looks; want the settle gate only", looks)
	}
	if len(ft.taps) != 2 {
		t.Fatalf("taps = %v; want two", ft.taps)
	}
}

func TestAWaitWithTextOnlyIgnoresADescOnlyNode(t *testing.T) {
	s, _ := matchServer(t, sendIconsScreen("Send"))
	rec := postInput(s, "dev1", `{"action":"wait","match":{"text":"Send","textOnly":true,"waitMs":150}}`)
	var body ErrorResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	if rec.Code != http.StatusNotFound || body.Code != ErrCodeNoMatch {
		t.Fatalf("status %d body %+v; want 404 noMatch", rec.Code, body)
	}
}

func TestASequenceTapThenWaitLooksPastTheTappedDescIcon(t *testing.T) {
	outgoing := sendIconsScreen("Send")
	s, _ := matchServer(t, outgoing, outgoing, sendButtonScreen())
	rec := postSequence(s, "dev1", `{"steps":[
		{"action":"tap","match":{"text":"Send"}},
		{"action":"wait","match":{"text":"Send","waitMs":2000}}]}`, nil)
	var resp SequenceResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusOK || !resp.OK || len(resp.Steps) != 2 {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	var wait InputResponse
	if err := json.Unmarshal(resp.Steps[1].Body, &wait); err != nil {
		t.Fatal(err)
	}
	if wait.Matched == nil || wait.Matched.Text != "Send" || wait.Matched.Desc != "" {
		t.Fatalf("wait matched %+v; want the Send button, not the icon", wait.Matched)
	}
}

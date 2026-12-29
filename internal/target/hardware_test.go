package target

import (
	"context"
	"encoding/json"
	"testing"
	"time"
)

func TestCheckoutSessionBindsOrderAndDecision(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	const id = "00000000-0000-4000-8000-000000000001"
	var c CheckoutSession
	var state TestState
	writes := 0
	send := func(v Sample) error {
		_, err := c.Exchange(ctx, v, func(run string) error {
			state = TestState{Run: run, Order: CheckoutOrder, PID: 21, Request: id}
			return nil
		}, func() ([]byte, error) { return json.Marshal(state) }, func(b []byte) error {
			writes++
			var data map[string]string
			if json.Unmarshal(b, &data) != nil || data["result"] != v.Decision || data["requestID"] != id || data["run"] != state.Run {
				t.Fatal("wrong checkout reply")
			}
			state.Request = ""
			if writes == 1 {
				state.Received = id
			}
			return nil
		})
		return err
	}
	v := Sample{Action: "launchTest", TestOwner: "viewer", App: CheckoutApp}
	if err := send(v); err != nil {
		t.Fatal(err)
	}
	v.Action, v.RequestID, v.Decision = "confirmBiometric", id, "approve"
	for _, change := range []func(*Sample){
		func(s *Sample) { s.Decision = "" },
		func(s *Sample) { s.Decision = "other" },
		func(s *Sample) { s.TestOwner = "other" },
		func(s *Sample) { s.RequestID = "00000000-0000-4000-8000-000000000002" },
		func(s *Sample) { s.App = "com.example.app" },
	} {
		bad := v
		change(&bad)
		if send(bad) == nil || writes != 0 {
			t.Fatal("accepted invalid decision")
		}
	}
	state.Order = "different"
	if send(v) == nil || writes != 0 {
		t.Fatal("unexpected order")
	}
	state.Order = CheckoutOrder
	if err := send(v); err != nil {
		t.Fatal(err)
	}
	state.Request = id
	if send(v) == nil || writes != 1 {
		t.Fatal("replay")
	}
	if err := send(Sample{Action: "launchTest", TestOwner: "viewer", App: CheckoutApp}); err != nil {
		t.Fatal(err)
	}
	v.Decision = "cancel"
	if send(v) == nil || writes != 2 {
		t.Fatal("accepted without receipt")
	}
}

func TestAutomaticRequestsBindOwnerLaunchAndKind(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	var c CheckoutSession
	const id = "00000000-0000-4000-8000-000000000001"
	state := TestState{Run: "abcdef0123456789abcdef0123456789", Automatic: true, PID: 10, Order: LoginTest, Request: id, Expires: time.Now().Unix() + 30}
	writes := 0
	send := func(v Sample) (SampleReply, error) {
		return c.Exchange(ctx, v, nil, func() ([]byte, error) { return json.Marshal(state) }, func(b []byte) error {
			writes++
			var data map[string]string
			if json.Unmarshal(b, &data) != nil || data["result"] != v.Decision || data["requestID"] != state.Request || data["run"] != state.Run {
				t.Fatal("wrong reply")
			}
			state.Received, state.Request = state.Request, ""
			return nil
		})
	}
	poll := Sample{App: CheckoutApp, TestOwner: "A", Action: "biometricStatus", Automatic: true}
	decision := Sample{App: CheckoutApp, TestOwner: "A", Action: "confirmBiometric", Automatic: true, RequestID: id, Decision: "login"}
	if _, err := send(decision); err == nil {
		t.Fatal("unobserved login")
	}
	valid := state
	for _, mutate := range []func(*TestState){
		func(s *TestState) { s.Expires = 1 }, func(s *TestState) { s.Automatic = false }, func(s *TestState) { s.Order = "unknown" }, func(s *TestState) { s.Run = "" }} {
		state = valid
		mutate(&state)
		if reply, err := send(poll); err != nil || reply.RequestID != "" {
			t.Fatal("invalid discovery")
		}
	}
	state = valid
	if r, err := send(poll); err != nil || r.RequestID != id || r.RequestKind != "login" {
		t.Fatal("missing login")
	}
	other := poll
	other.TestOwner = "B"
	if r, _ := send(other); r.RequestID != "" {
		t.Fatal("viewer stole login")
	}
	wrong := decision
	wrong.Decision = "approve"
	if _, err := send(wrong); err == nil {
		t.Fatal("checkout accepted for login")
	}
	for _, mutate := range []func(*TestState){
		func(s *TestState) { s.Expires = 1 }, func(s *TestState) { s.PID++ }, func(s *TestState) { s.Order = CheckoutOrder }, func(s *TestState) { s.Run = "1234567890abcdef1234567890abcdef" }} {
		state = valid
		mutate(&state)
		if _, err := send(decision); err == nil {
			t.Fatal("accepted stale decision")
		}
	}
	state = valid
	if _, err := send(decision); err != nil || writes != 1 {
		t.Fatalf("login: %v", err)
	}
	state.Request = id
	if _, err := send(decision); err == nil || writes != 1 {
		t.Fatal("replayed login")
	}
	state.Order, state.Request = CheckoutOrder, "00000000-0000-4000-8000-000000000002"
	decision.RequestID = state.Request
	if r, err := send(poll); err != nil || r.RequestKind != "checkout" {
		t.Fatal("missing order")
	}
	if _, err := send(decision); err == nil {
		t.Fatal("login approved checkout")
	}
	decision.Decision = "approve"
	if _, err := send(decision); err != nil || writes != 2 {
		t.Fatalf("checkout: %v", err)
	}
}

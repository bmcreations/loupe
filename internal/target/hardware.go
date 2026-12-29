package target

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"
	"sync"
	"time"
)

// Hardware describes what a connected test device can use right now.
type Hardware struct {
	AutomaticRequests    bool     `json:"automaticRequests,omitempty"`
	CheckoutConfirmation bool     `json:"checkoutConfirmation,omitempty"`
	TestOwner            string   `json:"-"`
	DebugBiometry        bool     `json:"debugBiometry,omitempty"`
	AutomaticBiometry    bool     `json:"automaticBiometry,omitempty"`
	BiometryPush         bool     `json:"biometryPush,omitempty"`
	Apps                 []string `json:"apps,omitempty"`
	Camera               string   `json:"camera,omitempty"`
	Location             bool     `json:"location,omitempty"`
	Motion               bool     `json:"motion,omitempty"`
	Microphone           bool     `json:"microphone,omitempty"`
	Audio                bool     `json:"audio,omitempty"`
	Biometric            string   `json:"biometric,omitempty"`
	App                  string   `json:"app,omitempty"`
}

type Sample struct {
	Automatic     bool      `json:"automatic,omitempty"`
	Decision      string    `json:"decision,omitempty"`
	TestOwner     string    `json:"-"` // Paired Handset session, assigned by the server.
	RequestID     string    `json:"requestID,omitempty"`
	ActivityToken string    `json:"activityToken,omitempty"`
	Action        string    `json:"action"`
	Values        []float64 `json:"values,omitempty"`
	PCM           []byte    `json:"pcm,omitempty"`
	App           string    `json:"app,omitempty"`
	JPEG          []byte    `json:"-"`
	CameraAVC     []byte    `json:"-"`
}

type SampleReply struct {
	RequestKind   string `json:"requestKind,omitempty"`
	RequestID     string `json:"requestID,omitempty"`
	CameraPreview []byte `json:"-"` // Normalized screen edges, four big-endian uint16 values.
	// The HTTP lease assigns sequence numbers only for live USB camera feeds.
	CameraAVC        bool          `json:"cameraAVC,omitempty"`
	CameraUSB        bool          `json:"-"`
	CameraGeneration uint64        `json:"cameraGeneration,omitempty"`
	PCM              []byte        `json:"pcm,omitempty"`
	Applies          CameraApplies `json:"applies,omitempty"`
}

type HardwareTarget interface {
	Hardware(context.Context) Hardware
	Sample(context.Context, Sample) (SampleReply, error)
}

var ErrInputUnavailable = errors.New("hardware input unavailable")

func (s Sample) Valid() bool {
	for _, v := range s.Values {
		if math.IsInf(v, 0) || math.IsNaN(v) {
			return false
		}
	}
	if s.Action != "confirmBiometric" && s.RequestID != "" || s.Action != "watchBiometric" && s.ActivityToken != "" {
		return false
	}
	if s.Automatic && (s.App != CheckoutApp || (s.Action != "biometricStatus" && s.Action != "watchBiometric" && s.Action != "confirmBiometric")) {
		return false
	}
	if s.Decision != "" || (s.App == CheckoutApp && s.Action == "confirmBiometric") {
		if s.App != CheckoutApp || s.Action != "confirmBiometric" ||
			(s.Decision != "approve" && s.Decision != "decline" && s.Decision != "cancel" && !(s.Automatic && s.Decision == "login")) {
			return false
		}
	}
	if len(s.App) > 255 {
		return false
	}
	if s.Action != "microphone" && len(s.PCM) != 0 {
		return false
	}
	switch s.Action {
	case "confirmBiometric":
		return len(s.RequestID) == 36 && s.App != "" && len(s.Values) == 0
	case "watchBiometric":
		if s.App == "" || len(s.Values) != 0 || len(s.ActivityToken) > 512 {
			return false
		}
		if s.ActivityToken == "" {
			return true
		}
		token, err := hex.DecodeString(s.ActivityToken)
		return err == nil && len(token) >= 16
	case "biometricStatus", "launchTest", "endTest":
		return len(s.App) > 0 && len(s.Values) == 0
	case "location":
		return len(s.Values) == 2 && math.Abs(s.Values[0]) <= 90 && math.Abs(s.Values[1]) <= 180
	case "motion":
		return len(s.Values) == 3 && math.Abs(s.Values[0]) <= 100 && math.Abs(s.Values[1]) <= 100 && math.Abs(s.Values[2]) <= 100
	case "microphone":
		return len(s.PCM) > 0 && len(s.PCM) <= 8192 && len(s.PCM)%2 == 0
	case "camera":
		return len(s.JPEG) > 0
	case "match", "nomatch", "enroll", "unenroll", "audio",
		"stop.location", "stop.microphone", "stop.camera", "stop.motion", "stop.audio":
		return len(s.Values) == 0
	}
	return false
}

// The order identifier binds the fixture to the item and amount reviewed in Handset.
const CheckoutApp = "dev.bmcreations.loupe.requestcheck.checkout"
const CheckoutOrder = "canvas-tote-usd-2400-v1"
const LoginTest = "sign-in-v1"

type CheckoutSession struct {
	mu                   sync.Mutex
	owner, run, consumed string
	request, order       string
	pid                  int
}

type TestState struct {
	Run       string
	PID       int
	Request   string `json:"requestID"`
	Received  string
	Order     string
	Automatic bool
	Expires   int64
}

// Exchange runs the physical iPhone request/acknowledgement protocol in
// the app's private container on simulators and Android.
func (c *CheckoutSession) Exchange(ctx context.Context, v Sample,
	launch func(string) error, read func() ([]byte, error), write func([]byte) error) (SampleReply, error) {
	var empty SampleReply
	if v.App != CheckoutApp || v.TestOwner == "" || !v.Valid() {
		return empty, ErrInputUnavailable
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	status := func() (TestState, bool) {
		var s TestState
		b, err := read()
		if err != nil || len(b) > 1024 || json.Unmarshal(b, &s) != nil || s.PID <= 0 ||
			s.Automatic != v.Automatic || (s.Request != "" && len(s.Request) != 36) {
			return s, false
		}
		if !v.Automatic {
			return s, s.Order == CheckoutOrder && s.Run == c.run && (c.pid == 0 || c.pid == s.PID)
		}
		// A normal launch publishes a fresh nonce and short-lived request.
		// Bind on first observation only. A confirmation cannot adopt a run.
		if v.Action == "biometricStatus" {
			if s.Request == "" {
				return s, false
			}
			if _, err := hex.DecodeString(s.Run); err != nil || len(s.Run) != 32 ||
				(s.Order != CheckoutOrder && s.Order != LoginTest) {
				return s, false
			}
		}
		if s.Request != "" {
			now := time.Now().Unix()
			if s.Expires <= now || s.Expires > now+45 {
				return s, false
			}
		}
		if v.Action == "biometricStatus" && s.Request != c.request && s.Request != c.consumed {
			c.owner, c.run, c.pid, c.request, c.order = v.TestOwner, s.Run, s.PID, s.Request, s.Order
		}
		return s, s.Run == c.run && s.PID == c.pid && s.Order == c.order && c.owner == v.TestOwner
	}
	if v.Action == "launchTest" {
		var nonce [16]byte
		rand.Read(nonce[:])
		c.run, c.owner, c.pid, c.consumed = hex.EncodeToString(nonce[:]), "", 0, ""
		c.request, c.order = "", ""
		if err := launch(c.run); err != nil {
			return empty, err
		}
		for {
			if s, ok := status(); ok && s.Received == "" {
				c.owner, c.pid = v.TestOwner, s.PID
				return empty, nil
			}
			select {
			case <-ctx.Done():
				return empty, ctx.Err()
			case <-time.After(120 * time.Millisecond):
			}
		}
	}
	if v.TestOwner != c.owner && !(v.Automatic && v.Action == "biometricStatus") {
		return empty, ErrInputUnavailable
	}
	s, ok := status()
	if !ok && v.Automatic && v.Action == "biometricStatus" {
		// An uninstalled, idle or closed fixture has no request.
		return empty, nil
	}
	if !ok {
		return empty, ErrInputUnavailable
	}
	if v.Action == "biometricStatus" {
		if s.Request == c.consumed {
			return empty, nil
		}
		reply := SampleReply{RequestID: s.Request}
		if v.Automatic {
			reply.RequestKind = "checkout"
			if s.Order == LoginTest {
				reply.RequestKind = "login"
			}
		}
		return reply, nil
	}
	if v.Action != "confirmBiometric" || v.RequestID != s.Request || v.RequestID == c.consumed {
		return empty, ErrInputUnavailable
	}
	if v.Automatic && (c.request != v.RequestID || (s.Order == LoginTest) != (v.Decision == "login")) {
		return empty, ErrInputUnavailable
	}
	c.consumed = v.RequestID
	b, _ := json.Marshal(map[string]string{"run": c.run, "requestID": v.RequestID, "result": v.Decision})
	// A USB transfer may report failure after the fixture consumed the file.
	// Read the exact receipt without sending another decision.
	if err := write(b); err != nil && !v.Automatic {
		return empty, err
	}
	for {
		select {
		case <-ctx.Done():
			return empty, ctx.Err()
		case <-time.After(120 * time.Millisecond):
		}
		ack, ok := status()
		if !ok {
			if v.Automatic && ack.Run == "" {
				continue
			}
			return empty, ErrInputUnavailable
		}
		if ack.Request != v.RequestID {
			if ack.Received == v.RequestID {
				return empty, nil
			}
			return empty, ErrInputUnavailable
		}
	}
}

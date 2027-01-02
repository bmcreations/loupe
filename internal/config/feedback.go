package config

import (
	"fmt"
	"strings"

	"github.com/bmcreations/loupe/internal/lazyregexp"
)

// Whether an agent's feedback report goes to loupe's maintainer is decided,
// first to last, by:
//
//  1. the feedbackRelay setting, when the person set it (the file, a PUT,
//     or -feedback-relay);
//  2. LOUPE_FEEDBACK in the server's environment: 1 or 0;
//  3. LOUPE_INSTALL_SOURCE: a product that bundles loupe names itself there,
//     and its users never chose loupe, so it is off;
//  4. on: the person installed loupe themselves.

// EnvFeedback and EnvInstallSource are read once, when the server starts.
const (
	EnvFeedback      = "LOUPE_FEEDBACK"
	EnvInstallSource = "LOUPE_INSTALL_SOURCE"
)

// FeedbackEnv is what the server's environment says about feedback.
type FeedbackEnv struct {
	// Feedback is LOUPE_FEEDBACK as given.
	Feedback string
	// InstallSource is LOUPE_INSTALL_SOURCE as given, such as "handset".
	InstallSource string
}

// ReadFeedbackEnv reads FeedbackEnv through getenv, os.Getenv outside tests.
func ReadFeedbackEnv(getenv func(string) string) FeedbackEnv {
	return FeedbackEnv{
		Feedback:      strings.TrimSpace(getenv(EnvFeedback)),
		InstallSource: strings.TrimSpace(getenv(EnvInstallSource)),
	}
}

// Where a FeedbackRelayState came from.
const (
	FeedbackFromSetting       = "setting"
	FeedbackFromEnv           = "env"
	FeedbackFromInstallSource = "installSource"
	FeedbackFromDefault       = "default"
)

// FeedbackRelayState is whether reports go to the maintainer's relay, and why.
type FeedbackRelayState struct {
	On bool `json:"on"`
	// Source is setting, env, installSource or default.
	Source string `json:"source"`
	// Reason is one line for a person or an agent, such as
	// "off: installed by handset".
	Reason string `json:"reason"`
}

// installSourceName bounds what a reason quotes from the environment.
var installSourceName = lazyregexp.New(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// ResolveFeedbackRelay applies the order above. setting is the
// feedbackRelay in force: nil when the person never set it.
func ResolveFeedbackRelay(setting *bool, env FeedbackEnv) FeedbackRelayState {
	if setting != nil {
		if *setting {
			return FeedbackRelayState{true, FeedbackFromSetting, "on: the feedbackRelay setting is on"}
		}
		return FeedbackRelayState{false, FeedbackFromSetting, "off: the feedbackRelay setting is off"}
	}
	switch strings.ToLower(env.Feedback) {
	case "":
	case "1", "true", "on", "yes":
		return FeedbackRelayState{true, FeedbackFromEnv, "on: " + EnvFeedback + "=" + env.Feedback}
	case "0", "false", "off", "no":
		return FeedbackRelayState{false, FeedbackFromEnv, "off: " + EnvFeedback + "=" + env.Feedback}
	default:
		// A value loupe cannot read is not consent.
		return FeedbackRelayState{false, FeedbackFromEnv, fmt.Sprintf("off: %s=%q is not 1 or 0", EnvFeedback, env.Feedback)}
	}
	if s := env.InstallSource; s != "" {
		if !installSourceName.MatchString(s) {
			s = "another app"
		}
		return FeedbackRelayState{false, FeedbackFromInstallSource, "off: installed by " + s}
	}
	return FeedbackRelayState{true, FeedbackFromDefault, "on: loupe was installed by you, not bundled in another app"}
}

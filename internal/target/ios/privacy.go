package ios

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// simctl names and TCC services differ. Both contacts choices share a
// decision. CoreLocation has no TCC row to read.
var privacyServices = map[string]string{
	"calendar": "Calendar", "contacts-limited": "AddressBook", "contacts": "AddressBook",
	"location": "", "location-always": "", "photos-add": "PhotosAdd", "photos": "Photos",
	"media-library": "MediaLibrary", "microphone": "Microphone", "motion": "Motion",
	"reminders": "Reminders", "siri": "Siri",
}

func CheckPrivacy(bundle, service, action string) error {
	if !ValidBundleID(bundle) {
		return errors.New("invalid bundle id")
	}
	if action != "grant" && action != "revoke" && action != "reset" {
		return errors.New("action must be grant, revoke or reset")
	}
	if service == "all" && action == "reset" {
		return nil
	}
	if _, ok := privacyServices[service]; !ok {
		return fmt.Errorf("service must be one of %s or all (reset only)", strings.Join(slices.Sorted(maps.Keys(privacyServices)), ", "))
	}
	return nil
}

// PrivacyKeys names the decisions to save, once per underlying service.
func PrivacyKeys(service string) []string {
	switch service {
	case "all":
		return []string{"calendar", "contacts", "location", "photos-add", "photos", "media-library", "microphone", "motion", "reminders", "siri"}
	case "contacts-limited":
		return []string{"contacts"}
	case "location-always":
		return []string{"location"}
	default:
		return []string{service}
	}
}

// PrivacyState returns the simctl action that would reproduce the
// decision. Refuse a change if we cannot read or reproduce the original.
func (s *Simulator) PrivacyState(ctx context.Context, bundle, service string) (string, error) {
	if err := CheckPrivacy(bundle, service, "reset"); err != nil {
		return "", err
	}
	if err := s.requireBooted(); err != nil {
		return "", err
	}
	name, ok := privacyServices[service]
	if !ok || !isUDID(s.UDID()) {
		return "", errors.New("invalid privacy lookup")
	}
	if name == "" {
		return "reset", nil
	}
	data, err := simDataDir(s.UDID())
	if err != nil {
		return "", err
	}
	db := filepath.Join(data, "Library", "TCC", "TCC.db")
	// Both interpolated values passed the allowlists above.
	sql := "SELECT auth_value FROM access WHERE client_type=0 AND client='" + bundle + "' AND service='kTCCService" + name + "'"
	out, err := exec.CommandContext(ctx, "/usr/bin/sqlite3", "-readonly", db, sql).Output()
	if err != nil {
		return "", fmt.Errorf("read privacy decision for %s: %w", service, err)
	}
	return privacyDecision(service, strings.TrimSpace(string(out)))
}

// ErrUnsupportedPrivacyDecision means TCC returned a decision simctl
// cannot write. A failed lookup leaves the decision unknown instead.
var ErrUnsupportedPrivacyDecision = errors.New("cannot reproduce privacy decision")

func privacyDecision(service, value string) (string, error) {
	switch value {
	case "":
		return "reset", nil
	case "0":
		return "revoke", nil
	case "2":
		return "grant", nil
	case "3":
		if privacyServices[service] == "AddressBook" {
			return "limited", nil
		}
	}
	if _, err := strconv.Atoi(value); err != nil {
		return "", fmt.Errorf("ambiguous privacy decision for %s", service)
	}
	return "", fmt.Errorf("%s: %w", service, ErrUnsupportedPrivacyDecision)
}

func (s *Simulator) SetPrivacy(ctx context.Context, bundle, service, action string) error {
	if err := CheckPrivacy(bundle, service, action); err != nil {
		return err
	}
	if err := s.requireBooted(); err != nil {
		return err
	}
	if !isUDID(s.UDID()) {
		return errors.New("invalid simulator id")
	}
	out, err := simctlOn(ctx, s.UDID(), "privacy", s.UDID(), action, service, bundle)
	if err != nil {
		return fmt.Errorf("simctl privacy: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

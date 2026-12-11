package cloud

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
)

// Credentials holds non-CLI authentication material for one provider. Secrets
// are stored in a 0600 JSON file beside loupe's config, never returned by
// GET /account, and never written to traces.
type Credentials struct {
	APIKey    string `json:"apiKey,omitempty"`
	Username  string `json:"username,omitempty"`
	AccessKey string `json:"accessKey,omitempty"`
	Region    string `json:"region,omitempty"`
	Profile   string `json:"profile,omitempty"`
	Scope     string `json:"scope,omitempty"`
}

// Empty reports whether no secret or login selector is populated.
func (c Credentials) Empty() bool {
	return c.APIKey == "" && c.Username == "" && c.AccessKey == "" && c.Profile == ""
}

// CredStore reads and writes per-provider credentials atomically with mode 0600.
type CredStore struct {
	mu   sync.Mutex
	path string
	data map[string]Credentials
}

// NewCredStore loads path if it exists. Missing files start empty without error.
func NewCredStore(path string) (*CredStore, error) {
	s := &CredStore{path: path, data: map[string]Credentials{}}
	if path == "" {
		return s, nil
	}
	b, err := readFileNoFollow(path, true)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read cloud credentials: %w", err)
	}
	if len(strings.TrimSpace(string(b))) == 0 {
		return s, nil
	}
	if err := json.Unmarshal(b, &s.data); err != nil {
		return nil, fmt.Errorf("parse cloud credentials: %w", err)
	}
	if s.data == nil {
		s.data = map[string]Credentials{}
	}
	return s, nil
}

// Get returns stored credentials for provider.
func (s *CredStore) Get(provider string) (Credentials, bool) {
	if s == nil {
		return Credentials{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.data[provider]
	return c, ok
}

// Set saves credentials for provider atomically with mode 0600.
func (s *CredStore) Set(provider string, c Credentials) error {
	if s == nil {
		return errors.New("credential store unavailable")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	prev, had := s.data[provider]
	s.data[provider] = c
	if err := s.saveLocked(); err != nil {
		if had {
			s.data[provider] = prev
		} else {
			delete(s.data, provider)
		}
		return err
	}
	return nil
}

// Delete removes stored credentials for provider.
func (s *CredStore) Delete(provider string) error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	prev, had := s.data[provider]
	if !had {
		return nil
	}
	delete(s.data, provider)
	if err := s.saveLocked(); err != nil {
		s.data[provider] = prev
		return err
	}
	return nil
}

// Resolve checks envFn first (if non-nil), falling back to stored credentials.
// The second return value is "env", "stored", or "".
func (s *CredStore) Resolve(provider string, envFn func() Credentials) (Credentials, string) {
	if envFn != nil {
		if c := envFn(); !c.Empty() {
			return c, "env"
		}
	}
	if c, ok := s.Get(provider); ok && !c.Empty() {
		return c, "stored"
	}
	return Credentials{}, ""
}

func (s *CredStore) saveLocked() error {
	if s.path == "" {
		return nil
	}
	return writeFileAtomic(s.path, s.data, 0o600)
}

func marshalState(v any) ([]byte, error) {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(b, '\n'), nil
}

// Package secretstore keeps relay credentials in an encrypted file inside the
// state directory instead of the process environment (FR-10.2 as amended by
// D23).
//
// Why a file at all, when the environment already works: the environment is
// owned by whoever starts the process. Rotating a key meant editing
// /etc/llm-api-gateway/env and restarting, and the CLI could not read or write
// it at all — an operator had to know the deployment's secret layout. A file in
// the state directory is the same artifact the rest of the gateway already
// persists, so the console, the CLI and the service see one source of truth.
//
// Why encrypted rather than plain: the state directory is 0700 and owned by the
// service account, but it is also the directory operators copy, back up and
// occasionally tar over SSH. A plain JSON file turns "I copied the state to
// debug something" into "I leaked every upstream key". The encryption key lives
// in a separate 0600 file next to it, so a copied state directory without that
// file is not a credential leak.
//
// The cipher is AES-256-GCM with a random nonce per value. This is not a
// password-derived scheme: there is no passphrase to lose, and the threat it
// addresses is an accidental copy, not a root compromise (root can read both
// files, and no file permission fixes that).
package secretstore

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"llm-api-gateway/internal/store"
)

// FileName is the credential file inside the state directory.
const FileName = "secrets.json"

// keyFileName is the encryption key beside it.
const keyFileName = "secrets.key"

// backups is how many rotated copies to keep, matching the rest of the state.
const backups = 7

// ErrNotFound means no credential file has been written yet.
var ErrNotFound = errors.New("secretstore: no credential file")

// ErrBadKey means the key file exists but cannot be used.
var ErrBadKey = errors.New("secretstore: encryption key is unusable")

// file is the on-disk shape. Values are base64(nonce || ciphertext).
type file struct {
	Version int               `json:"version"`
	Values  map[string]string `json:"values"`
}

// Store is the credential set for one state directory.
//
// A Store is safe for concurrent use; the gateway reads credentials on the
// request path while the console writes them.
type Store struct {
	mu     sync.RWMutex
	path   string
	key    []byte
	values map[string]string
}

// Open loads the credential file, creating the encryption key on first use.
//
// A missing file is not an error: it is the normal first run. A file that
// exists but cannot be decrypted is an error, because silently starting with no
// credentials would make every upstream call fail in a way that looks like a
// relay outage.
func Open(stateDir string) (*Store, error) {
	s := &Store{
		path:   filepath.Join(stateDir, FileName),
		values: map[string]string{},
	}

	key, err := loadOrCreateKey(filepath.Join(stateDir, keyFileName))
	if err != nil {
		return nil, err
	}
	s.key = key

	data, err := os.ReadFile(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, fmt.Errorf("secretstore: read %s: %w", s.path, err)
	}

	var f file
	if err := json.Unmarshal(data, &f); err != nil {
		return nil, fmt.Errorf("secretstore: %s is not valid JSON: %w", s.path, err)
	}
	for name, encoded := range f.Values {
		plain, err := s.decrypt(encoded)
		if err != nil {
			return nil, fmt.Errorf("secretstore: cannot decrypt %q: %w", name, err)
		}
		s.values[name] = plain
	}
	return s, nil
}

// loadOrCreateKey reads the key file, generating one if it is absent.
func loadOrCreateKey(path string) ([]byte, error) {
	data, err := os.ReadFile(path)
	if err == nil {
		key, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(data)))
		if err != nil || len(key) != 32 {
			return nil, fmt.Errorf("%w: %s", ErrBadKey, path)
		}
		return key, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("secretstore: read %s: %w", path, err)
	}

	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return nil, fmt.Errorf("secretstore: generate key: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("secretstore: create dir: %w", err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), keyFileName+".tmp-*")
	if err != nil {
		return nil, fmt.Errorf("secretstore: temp key: %w", err)
	}
	name := tmp.Name()
	defer func() { _ = os.Remove(name) }()
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return nil, fmt.Errorf("secretstore: chmod key: %w", err)
	}
	if _, err := tmp.Write([]byte(base64.StdEncoding.EncodeToString(key) + "\n")); err != nil {
		tmp.Close()
		return nil, fmt.Errorf("secretstore: write key: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return nil, fmt.Errorf("secretstore: close key: %w", err)
	}
	if err := os.Rename(name, path); err != nil {
		return nil, fmt.Errorf("secretstore: install key: %w", err)
	}
	return key, nil
}

// Get returns one credential, or "" when it is not set.
func (s *Store) Get(name string) string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.values[name]
}

// Set stores one credential and persists the file.
func (s *Store) Set(name, value string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if value == "" {
		delete(s.values, name)
	} else {
		s.values[name] = value
	}
	return s.saveLocked()
}

// SetMany stores several credentials in one write.
func (s *Store) SetMany(values map[string]string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for name, value := range values {
		if value == "" {
			delete(s.values, name)
			continue
		}
		s.values[name] = value
	}
	return s.saveLocked()
}

// Delete removes one credential.
func (s *Store) Delete(name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.values, name)
	return s.saveLocked()
}

// Rename moves one credential to a new name.
//
// It exists because the store key is the source id (D24): renaming a source in
// config must move the credential with it, or the source silently loses its key.
// Renaming onto an existing name is refused rather than overwriting: the other
// credential would become unreachable with no trace of what happened.
func (s *Store) Rename(oldName, newName string) error {
	if oldName == "" || newName == "" {
		return fmt.Errorf("secretstore: rename needs both names")
	}
	if oldName == newName {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	value, ok := s.values[oldName]
	if !ok {
		return fmt.Errorf("secretstore: no credential named %q", oldName)
	}
	if _, exists := s.values[newName]; exists {
		return fmt.Errorf("secretstore: a credential named %q already exists", newName)
	}
	delete(s.values, oldName)
	s.values[newName] = value
	return s.saveLocked()
}

// Names lists the credential names in a stable order.
func (s *Store) Names() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]string, 0, len(s.values))
	for name := range s.values {
		out = append(out, name)
	}
	sortStrings(out)
	return out
}

// Len reports how many credentials are stored.
func (s *Store) Len() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.values)
}

// saveLocked writes the encrypted file. Callers hold the write lock.
func (s *Store) saveLocked() error {
	f := file{Version: 1, Values: map[string]string{}}
	for name, value := range s.values {
		encoded, err := s.encrypt(value)
		if err != nil {
			return err
		}
		f.Values[name] = encoded
	}
	if err := store.Save(s.path, f, backups); err != nil {
		return fmt.Errorf("secretstore: save: %w", err)
	}
	return nil
}

func (s *Store) encrypt(plain string) (string, error) {
	block, err := aes.NewCipher(s.key)
	if err != nil {
		return "", fmt.Errorf("secretstore: cipher: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", fmt.Errorf("secretstore: gcm: %w", err)
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", fmt.Errorf("secretstore: nonce: %w", err)
	}
	sealed := gcm.Seal(nonce, nonce, []byte(plain), nil)
	return base64.StdEncoding.EncodeToString(sealed), nil
}

func (s *Store) decrypt(encoded string) (string, error) {
	sealed, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return "", fmt.Errorf("not base64: %w", err)
	}
	block, err := aes.NewCipher(s.key)
	if err != nil {
		return "", fmt.Errorf("cipher: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", fmt.Errorf("gcm: %w", err)
	}
	if len(sealed) < gcm.NonceSize() {
		return "", errors.New("ciphertext is too short")
	}
	nonce, ciphertext := sealed[:gcm.NonceSize()], sealed[gcm.NonceSize():]
	plain, err := gcm.Open(nil, nonce, ciphertext, nil)
	if err != nil {
		return "", fmt.Errorf("authentication failed: %w", err)
	}
	return string(plain), nil
}

// sortStrings is insertion sort: the lists are tiny and this keeps the package
// free of a sort import for one call.
func sortStrings(v []string) {
	for i := 1; i < len(v); i++ {
		for j := i; j > 0 && v[j] < v[j-1]; j-- {
			v[j], v[j-1] = v[j-1], v[j]
		}
	}
}

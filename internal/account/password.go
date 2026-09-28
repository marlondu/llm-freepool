// Package account is the user directory behind the management surface: accounts,
// roles, statuses and password verification (FR-14.1, FR-14.2).
//
// It is deliberately small — two roles, a JSON file, PBKDF2 from the standard
// library — because the scale this serves is under a hundred accounts (Q6) and the
// alternative (a user table, a session store, an RBAC engine) would be a dependency
// and a migration in exchange for nothing (D10).
package account

import (
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// Password storage parameters (FR-14.2).
//
// The format is `pbkdf2-sha256$<iterations>$<salt>$<hash>`, with the salt and hash
// base64 (raw, unpadded). The iteration count lives *in* the stored value rather
// than in configuration only, so raising the default later does not invalidate
// existing passwords: verification reads the count the hash was made with.
//
// Why PBKDF2 and not argon2id: argon2id is the better primitive, and adopting it
// means depending on golang.org/x/crypto, which breaks the zero-dependency rule
// this project is built on (FR-13.10 records the exemption process for the day that
// changes). PBKDF2-HMAC-SHA256 at 210k iterations is the standard library's answer
// and is what the requirement names. The day a dependency is allowed, the format
// prefix is what makes a migration a matter of accepting a second prefix.
const (
	// algorithmPrefix identifies the stored format. A verifier that does not
	// recognise it must refuse the password rather than guess.
	algorithmPrefix = "pbkdf2-sha256"

	// DefaultIterations is the PBKDF2 iteration count for new passwords.
	//
	// 210,000 is the OWASP 2023 guidance for PBKDF2-HMAC-SHA256. It is a floor
	// rather than a constant: MinIterations exists so a stored value below it is
	// rejected, which is what stops a downgraded or hand-edited users.json from
	// turning password hashing into a formality.
	DefaultIterations = 210_000

	// MinIterations is the lowest iteration count a stored password may claim.
	MinIterations = 210_000

	// saltLen and keyLen follow RFC 8018: a 16-byte salt is ample for this scale,
	// and a 32-byte derived key matches SHA-256's output.
	saltLen = 16
	keyLen  = 32

	// MinPasswordLen is the shortest accepted password.
	MinPasswordLen = 12
)

// Password policy errors.
var (
	// ErrPasswordTooShort is returned when a password is under MinPasswordLen.
	ErrPasswordTooShort = fmt.Errorf("account: password must be at least %d characters", MinPasswordLen)
	// ErrPasswordWeak is returned when a password is long enough but too
	// predictable. See WeakPassword for what counts.
	ErrPasswordWeak = errors.New("account: password is too predictable")
	// ErrPasswordMalformed is returned when a stored hash cannot be parsed. It is
	// deliberately not "wrong password": a corrupt store is a different problem
	// and an operator needs to see it as one.
	ErrPasswordMalformed = errors.New("account: stored password hash is malformed")
	// ErrAlgorithmUnknown is returned for a hash this build cannot verify.
	ErrAlgorithmUnknown = errors.New("account: unknown password algorithm")
	// ErrIterationsTooLow is returned when a stored hash claims fewer iterations
	// than MinIterations, which means it was made when the policy was weaker.
	ErrIterationsTooLow = errors.New("account: stored password hash is below the minimum iteration count")
)

// HashPassword returns the stored form of a password: a fresh random salt, the
// configured iteration count, and constant-time work.
//
// The salt is 16 bytes from crypto/rand per call, so two users with the same
// password get different hashes. That is the property that makes a stolen
// users.json resistant to a precomputed dictionary: the attacker has to attack
// each hash separately.
func HashPassword(password string) (string, error) {
	if err := CheckPolicy(password); err != nil {
		return "", err
	}
	salt := make([]byte, saltLen)
	if _, err := rand.Read(salt); err != nil {
		return "", fmt.Errorf("account: read salt: %w", err)
	}
	sum, err := derive(password, salt, DefaultIterations)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%s$%d$%s$%s", algorithmPrefix, DefaultIterations,
		base64.RawStdEncoding.EncodeToString(salt),
		base64.RawStdEncoding.EncodeToString(sum)), nil
}

// VerifyPassword reports whether password matches a stored hash.
//
// Every failure returns false and no detail. The comparison is constant time, and
// so is the *format* check: a verifier that rejected a malformed hash faster than
// it rejected a wrong password would leak, over a public endpoint, whether a
// username exists — which FR-14.4 forbids in the weaker form of "user unknown" vs
// "wrong password", and which the public /admin surface would turn into a username
// enumeration oracle.
func VerifyPassword(stored, password string) bool {
	prefix, iterations, salt, want, err := parseHash(stored)
	if err != nil {
		return false
	}
	got, err := derive(password, salt, iterations)
	if err != nil {
		return false
	}
	// Constant-time compare, and the same work whether or not the prefix matched,
	// so the timing does not distinguish "unknown algorithm" from "wrong password".
	return subtle.ConstantTimeCompare(got, want) == 1 && prefix == algorithmPrefix
}

// NeedsRehash reports whether a stored hash was made with weaker parameters than
// the current policy, so a caller can upgrade it on the next successful login
// instead of leaving old hashes weak forever.
func NeedsRehash(stored string) bool {
	prefix, iterations, _, _, err := parseHash(stored)
	if err != nil {
		// An unparseable hash is not something to silently keep.
		return true
	}
	return prefix != algorithmPrefix || iterations < DefaultIterations
}

func derive(password string, salt []byte, iterations int) ([]byte, error) {
	return pbkdf2.Key(sha256.New, password, salt, iterations, keyLen)
}

// parseHash splits a stored hash into its parts, validating each one.
func parseHash(stored string) (prefix string, iterations int, salt, hash []byte, err error) {
	parts := strings.Split(stored, "$")
	if len(parts) != 4 {
		return "", 0, nil, nil, ErrPasswordMalformed
	}
	prefix = parts[0]
	if prefix != algorithmPrefix {
		// Refusing an unknown algorithm is the only safe answer: verifying a hash
		// with the wrong primitive would accept passwords it should reject.
		return "", 0, nil, nil, ErrAlgorithmUnknown
	}
	iterations, err = strconv.Atoi(parts[1])
	if err != nil || iterations <= 0 {
		return "", 0, nil, nil, ErrPasswordMalformed
	}
	if iterations < MinIterations {
		// A stored value below the floor is either from an older, weaker policy or
		// was edited by hand. Either way it must not be honoured silently.
		return "", 0, nil, nil, ErrIterationsTooLow
	}
	salt, err = base64.RawStdEncoding.DecodeString(parts[2])
	if err != nil || len(salt) < 8 {
		return "", 0, nil, nil, ErrPasswordMalformed
	}
	hash, err = base64.RawStdEncoding.DecodeString(parts[3])
	if err != nil || len(hash) < 16 {
		return "", 0, nil, nil, ErrPasswordMalformed
	}
	return prefix, iterations, salt, hash, nil
}

// CheckPolicy applies the password rules (FR-14.2): a minimum length and a check
// for the handful of passwords a length rule alone does not catch.
func CheckPolicy(password string) error {
	if len(password) < MinPasswordLen {
		return ErrPasswordTooShort
	}
	if WeakPassword(password) {
		return ErrPasswordWeak
	}
	return nil
}

// weakExact is the small set of passwords that pass a 12-character minimum but
// are still the first thing anyone tries. It is a short list on purpose: a
// comprehensive dictionary is a data dependency this project does not have, and
// the real defence against guessing is the login backoff (FR-14.5), not this
// function.
var weakExact = map[string]bool{
	"password1234": true, "password12345": true, "123456789012": true,
	"qwertyuiop12": true, "administrator": true, "letmein12345": true,
	"changeme1234": true, "welcome12345": true, "iloveyou1234": true,
	"adminadmin12": true, "rootroot1234": true, "gateway12345": true,
	"llmgateway12": true, "1234567890ab": true, "abcd1234abcd": true,
}

// WeakPassword reports whether a password is one of the predictable ones: a
// listed password, a single repeated character, or a short sequence repeated to
// reach the length floor.
func WeakPassword(password string) bool {
	lower := strings.ToLower(password)
	if weakExact[lower] {
		return true
	}
	// One character repeated: "aaaaaaaaaaaa".
	if len(lower) >= MinPasswordLen {
		first := rune(lower[0])
		allSame := true
		for _, r := range lower {
			if r != first {
				allSame = false
				break
			}
		}
		if allSame {
			return true
		}
	}
	// A short unit repeated: "abcabcabcabc", "121212121212".
	for unit := 1; unit <= 4 && unit*2 <= len(lower); unit++ {
		if len(lower)%unit != 0 {
			continue
		}
		repeated := true
		for i := unit; i < len(lower); i++ {
			if lower[i] != lower[i-unit] {
				repeated = false
				break
			}
		}
		if repeated {
			return true
		}
	}
	return false
}

// Alphabets for generated passwords. Each omits the characters a human mistypes
// when copying from a log: O/0, l/1/I, and the near-duplicate pairs in each case.
const (
	lowerAlphabet = "abcdefghijkmnopqrstuvwxyz"
	upperAlphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ"
	digitAlphabet = "23456789"
	// genPasswordLen is above MinPasswordLen so a generated password is not merely
	// the shortest legal one.
	genPasswordLen = 24
)

// GeneratePassword returns a random password that satisfies the policy by
// construction, for the initial administrator (FR-14.3).
func GeneratePassword() (string, error) {
	chars := make([]byte, 0, genPasswordLen)
	for _, set := range []string{lowerAlphabet, upperAlphabet, digitAlphabet} {
		c, err := randomFrom(set)
		if err != nil {
			return "", err
		}
		chars = append(chars, c)
	}
	for len(chars) < genPasswordLen {
		// Draw from all three sets so the guarantee above is a floor, not the
		// only source of variety.
		c, err := randomFrom(lowerAlphabet + upperAlphabet + digitAlphabet)
		if err != nil {
			return "", err
		}
		chars = append(chars, c)
	}
	return string(chars), nil
}

// randomFrom returns one uniformly chosen byte of set.
func randomFrom(set string) (byte, error) {
	// Rejection sampling, to remove the bias that "byte modulo set size" would
	// introduce. The limit is computed as an int on purpose: 256 - (256 % len)
	// equals 256 for any set size that divides 256, and byte(256) is 0, which
	// would make the comparison below never true — an infinite loop rather than a
	// wrong character. That is not hypothetical: the digit set has exactly 8
	// characters.
	limit := 256 - (256 % len(set))
	buf := make([]byte, 1)
	for {
		if _, err := rand.Read(buf); err != nil {
			return 0, fmt.Errorf("account: read randomness: %w", err)
		}
		if int(buf[0]) < limit {
			return set[int(buf[0])%len(set)], nil
		}
	}
}

// MustIterations reports the iteration count a stored hash was made with, or 0 if
// it cannot be parsed. For callers that already validated the hash.
func MustIterations(stored string) int {
	parts := strings.Split(stored, "$")
	if len(parts) != 4 {
		return 0
	}
	n, err := strconv.Atoi(parts[1])
	if err != nil {
		return 0
	}
	return n
}

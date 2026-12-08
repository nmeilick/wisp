package netserve

import (
	"bufio"
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/argon2"
	"golang.org/x/crypto/bcrypt"
)

// Passwords checks basic-auth user names and passwords against a password file. Each line of the file is
// "user:hash"; blank lines and lines starting with '#' are ignored. A hash is a bcrypt hash ("$2a$", "$2b$", or
// "$2y$") or an argon2id hash in the PHC string form ("$argon2id$v=19$m=...,t=...,p=...$salt$hash", base64 without
// padding), such as [HashPassword] produces.
//
// The file is read again when it changes, at most every few seconds, so removing a user takes effect without a
// restart; a removed file revokes every user, and a file that no longer parses keeps the previous users while the
// server logs the error once.
// Verification takes constant time per hash, and an unknown user costs as much as a known one unless
// Auth.BasicTokens takes unknown users' passwords as tokens.
type Passwords struct {
	path string
	now  func() time.Time

	mu      sync.Mutex
	users   map[string]string // user to hash
	dummy   string            // hashed random password, verified for unknown users
	stamp   string
	checked time.Time
	cacheK  []byte // HMAC key of the cache of recent successes
	cache   map[[sha256.Size]byte]time.Time
}

const (
	passwordsRecheck = 5 * time.Second
	verifiedTTL      = 5 * time.Minute // how long a verified password skips the slow hash
	maxVerified      = 1024
	maxPasswordBytes = 1024
)

// LoadPasswords reads a password file. now may be nil for time.Now.
func LoadPasswords(path string, now func() time.Time) (*Passwords, error) {
	if now == nil {
		now = time.Now
	}
	p := &Passwords{path: path, now: now, cacheK: make([]byte, 32)}
	if _, err := rand.Read(p.cacheK); err != nil {
		return nil, err
	}
	dummy, err := HashPassword(p.cacheK) // any password nobody knows
	if err != nil {
		return nil, err
	}
	p.dummy = dummy
	stamp, err := fileStamp(path)
	if err != nil {
		return nil, fmt.Errorf("netserve: reading the password file: %w", err)
	}
	users, err := readPasswords(path)
	if err != nil {
		return nil, err
	}
	p.users, p.stamp, p.checked = users, stamp, now()
	return p, nil
}

// Users returns the number of users in the file.
func (p *Passwords) Users() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.users)
}

func readPasswords(path string) (map[string]string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("netserve: reading the password file: %w", err)
	}
	users := map[string]string{}
	sc := bufio.NewScanner(bytes.NewReader(data))
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" || line[0] == '#' {
			continue
		}
		user, hash, ok := strings.Cut(line, ":")
		if !ok || user == "" {
			return nil, fmt.Errorf("netserve: %s line %d: want user:hash", path, n)
		}
		if _, err := parseHash(hash); err != nil {
			return nil, fmt.Errorf("netserve: %s line %d: %w", path, n, err)
		}
		if _, dup := users[user]; dup {
			return nil, fmt.Errorf("netserve: %s line %d: the user %q appears twice", path, n, user)
		}
		users[user] = hash
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("netserve: reading the password file: %w", err)
	}
	return users, nil
}

// lookup returns the hash of a user, reloading the file when it changed.
func (p *Passwords) lookup(user string) (hash string, ok bool, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if now := p.now(); now.Sub(p.checked) >= passwordsRecheck {
		p.checked = now
		stamp, serr := fileStamp(p.path)
		if serr != nil {
			stamp = "missing"
		}
		if stamp != p.stamp {
			p.stamp = stamp // a broken file is reported once, not on every check
			users, rerr := readPasswords(p.path)
			switch {
			case rerr == nil:
				p.users = users
			case serr != nil:
				p.users = map[string]string{} // a removed file revokes every user
			}
			clear(p.cache)
			err = rerr
		}
	}
	hash, ok = p.users[user]
	if !ok {
		hash = p.dummy
	}
	return hash, ok, err
}

// cacheKey identifies a verified user and password without keeping the password or a fast hash of it that would
// outlive the process: the key is random per process.
func (p *Passwords) cacheKey(user, password, hash string) [sha256.Size]byte {
	m := hmac.New(sha256.New, p.cacheK)
	for _, s := range []string{user, password, hash} {
		m.Write([]byte(strconv.Itoa(len(s))))
		m.Write([]byte{':'})
		m.Write([]byte(s))
	}
	var k [sha256.Size]byte
	m.Sum(k[:0])
	return k
}

func (p *Passwords) cached(k [sha256.Size]byte) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	t, ok := p.cache[k]
	return ok && p.now().Before(t)
}

func (p *Passwords) remember(k [sha256.Size]byte) {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.now()
	if p.cache == nil {
		p.cache = map[[sha256.Size]byte]time.Time{}
	}
	if len(p.cache) >= maxVerified {
		for k, t := range p.cache {
			if !now.Before(t) {
				delete(p.cache, k)
			}
		}
		if len(p.cache) >= maxVerified {
			clear(p.cache)
		}
	}
	p.cache[k] = now.Add(verifiedTTL)
}

// verify reports whether the password is right for the user, and whether the user is in the file. slow runs the
// hash check; the server passes a function that bounds how many hashes run at once. Browsers send basic
// credentials with every request, so a success is remembered for a few minutes and repeated requests skip the hash.
// With equalize, an unknown user costs one hash too, so timing does not tell which users exist; without it (when an
// unknown user's password is taken as a token) unknown users cost nothing.
func (p *Passwords) verify(user, password string, equalize bool, slow func(func() bool) bool) (match, known bool, err error) {
	if len(user) > maxPasswordBytes || len(password) > maxPasswordBytes {
		return false, false, nil
	}
	hash, known, err := p.lookup(user)
	k := p.cacheKey(user, password, hash)
	if known && p.cached(k) {
		return true, true, err
	}
	if !known && !equalize {
		return false, false, err
	}
	match = slow(func() bool { return checkHash(hash, password) })
	if !known {
		return false, false, err
	}
	if match {
		p.remember(k)
	}
	return match, true, err
}

// argon2Params are the cost parameters of an argon2id hash.
type argon2Params struct {
	memory  uint32 // KiB
	time    uint32
	threads uint8
	salt    []byte
	key     []byte
}

type parsedHash struct {
	bcrypt bool
	argon  argon2Params
}

func parseHash(h string) (parsedHash, error) {
	switch {
	case strings.HasPrefix(h, "$2a$"), strings.HasPrefix(h, "$2b$"), strings.HasPrefix(h, "$2y$"):
		if _, err := bcrypt.Cost([]byte(h)); err != nil {
			return parsedHash{}, fmt.Errorf("a malformed bcrypt hash: %w", err)
		}
		return parsedHash{bcrypt: true}, nil
	case strings.HasPrefix(h, "$argon2id$"):
		a, err := parseArgon2(h)
		return parsedHash{argon: a}, err
	default:
		return parsedHash{}, errors.New("the hash is neither bcrypt nor argon2id")
	}
}

// Bounds on argon2id parameters, so a password file cannot make one check take unbounded memory or time.
const (
	maxArgonMemory  = 1 << 20 // KiB: 1 GiB
	maxArgonTime    = 16
	maxArgonThreads = 64
)

func parseArgon2(h string) (argon2Params, error) {
	bad := func(why string) (argon2Params, error) {
		return argon2Params{}, fmt.Errorf("a malformed argon2id hash: %s", why)
	}
	parts := strings.Split(h, "$") // "", "argon2id", "v=19", "m=..,t=..,p=..", salt, key
	if len(parts) != 6 || parts[2] != "v=19" {
		return bad("want $argon2id$v=19$m=M,t=T,p=P$salt$hash")
	}
	var a argon2Params
	for _, kv := range strings.Split(parts[3], ",") {
		k, v, _ := strings.Cut(kv, "=")
		n, err := strconv.ParseUint(v, 10, 32)
		if err != nil || n == 0 {
			return bad("parameter " + kv)
		}
		switch k {
		case "m":
			a.memory = uint32(n)
		case "t":
			a.time = uint32(n)
		case "p":
			if n > maxArgonThreads {
				return bad("too many threads")
			}
			a.threads = uint8(n)
		default:
			return bad("unknown parameter " + k)
		}
	}
	if a.memory == 0 || a.time == 0 || a.threads == 0 {
		return bad("m, t, and p are required")
	}
	if a.memory > maxArgonMemory || a.time > maxArgonTime {
		return bad("the cost is beyond the limits (1 GiB, 16 passes)")
	}
	var err error
	if a.salt, err = base64.RawStdEncoding.DecodeString(parts[4]); err != nil || len(a.salt) < 8 {
		return bad("the salt")
	}
	if a.key, err = base64.RawStdEncoding.DecodeString(parts[5]); err != nil || len(a.key) < 16 || len(a.key) > 64 {
		return bad("the hash")
	}
	return a, nil
}

// checkHash compares a password with a hash in constant time.
func checkHash(hash, password string) bool {
	ph, err := parseHash(hash)
	if err != nil {
		return false
	}
	if ph.bcrypt {
		return bcrypt.CompareHashAndPassword([]byte(hash), []byte(password)) == nil
	}
	a := ph.argon
	got := argon2.IDKey([]byte(password), a.salt, a.time, a.memory, a.threads, uint32(len(a.key)))
	return subtle.ConstantTimeCompare(got, a.key) == 1
}

// HashPassword returns an argon2id hash of a password for a password file, with the parameters OWASP recommends
// (19 MiB, two passes, one thread) and a random salt.
func HashPassword(password []byte) (string, error) {
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	const memory, passes, threads = 19 * 1024, 2, 1
	key := argon2.IDKey(password, salt, passes, memory, threads, 32)
	return fmt.Sprintf("$argon2id$v=19$m=%d,t=%d,p=%d$%s$%s", memory, passes, threads,
		base64.RawStdEncoding.EncodeToString(salt), base64.RawStdEncoding.EncodeToString(key)), nil
}

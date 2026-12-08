package access

import (
	"bytes"
	"crypto/rand"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/nmeilick/wisp/api"
)

// FileName is the name of the token file in a realm's state directory.
const FileName = "tokens.json"

// fileVersion is the version of the token file's format.
const fileVersion = 1

// Options configure a [Store].
type Options struct {
	// Path is the token file. Empty keeps the tokens in memory only. Its directory is created with mode 0700.
	Path string
	// WeakTokens accepts human-chosen token secrets. By default only generated tokens (api.NewToken: "wtk_" and
	// 256 random bits) are accepted, because a stored SHA-256 hash and an online check can be guessed quickly for a
	// short secret; per-client backoff only slows guessing down.
	WeakTokens bool
	// Now is the clock that decides expiry; nil means time.Now.
	Now    func() time.Time
	Logger *slog.Logger
}

// Store keeps the tokens of locked sessions and groups and the daemon token, as hashes. It is safe for concurrent
// use. Create it with [Open].
type Store struct {
	path string
	weak bool
	now  func() time.Time
	log  *slog.Logger
	// internal is a daemon credential that exists only in this process's memory; see InternalCredential.
	internal       string
	internalHash   Hash
	internalCreate time.Time

	mu    sync.RWMutex
	locks map[Object][]Token
	meta  map[Object][]string // the suggest meta allowlists of locks that name one
	revs  map[Object]uint64   // the revision of each lock (Lock.Revision)
	// retired holds the hashes of tokens removed in this process (deleted, expired, unlocked), so a client that keeps
	// presenting a token it once had is not taken for a guesser; see Known.
	retired map[Hash]struct{}
}

// maxRetired bounds the retired hashes a store remembers.
const maxRetired = 4096

// Open returns a store with the tokens of the file at o.Path, or an empty store when the file does not exist. A
// file that exists but cannot be read or parsed is an error, never an empty store.
func Open(o Options) (*Store, error) {
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}
	internal, err := api.NewToken(nil)
	if err != nil {
		return nil, err
	}
	s := &Store{path: o.Path, weak: o.WeakTokens, now: o.Now, log: o.Logger, locks: map[Object][]Token{},
		meta: map[Object][]string{}, revs: map[Object]uint64{}, retired: map[Hash]struct{}{}, internal: internal, internalHash: HashSecret(internal), internalCreate: o.Now()}
	if s.path == "" {
		return s, nil
	}
	data, err := os.ReadFile(s.path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return s, nil
	case err != nil:
		return nil, fmt.Errorf("reading the token file: %w", err)
	}
	if err := s.decode(data); err != nil {
		return nil, fmt.Errorf("reading the token file %s: %w", s.path, err)
	}
	return s, nil
}

// InternalCredential returns a daemon credential with the own role that exists only in this process's memory and
// is never stored or listed. A layer in front of the API that authenticated a request by other means (a password,
// a browser login, a client certificate) adds it to the principal's tokens to give it the daemon token's authority.
// It must never leave the process.
func (s *Store) InternalCredential() string { return s.internal }

// Locked reports whether the object has a lock. For the daemon, it reports whether a daemon token exists.
func (s *Store) Locked(o Object) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	_, ok := s.locks[o]
	return ok
}

// Get returns the object's lock, for a backend that keeps a copy (a holder's session record).
func (s *Store) Get(o Object) (Lock, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	t, ok := s.locks[o]
	return Lock{Object: o, Tokens: slices.Clone(t), SuggestMeta: slices.Clone(s.meta[o]), Revision: s.revs[o]}, ok
}

// SuggestMeta returns the meta allowlist of suggest tokens on a locked object (see api.LockSpec.SuggestMeta); nil
// means api.DefaultSuggestMeta.
func (s *Store) SuggestMeta(o Object) []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.meta[o]
}

// checkSecret refuses a human-chosen secret unless the store accepts weak tokens.
func (s *Store) checkSecret(field, secret string) error {
	if s.weak || strings.HasPrefix(secret, api.TokenPrefix) {
		return nil
	}
	return api.Invalid(field, "only generated tokens (%s...) are accepted; human-chosen secrets are too easy to guess",
		api.TokenPrefix)
}

// Lock locks an object with the spec's tokens. It fails with conflict when the object is locked already. The daemon
// takes tokens through AddToken.
func (s *Store) Lock(o Object, spec api.LockSpec) error {
	if o.Kind == ObjectDaemon {
		return api.Invalid("", "the daemon has tokens, not a lock")
	}
	if err := spec.Validate("lock"); err != nil {
		return err
	}
	for i, t := range spec.Tokens {
		if err := s.checkSecret(fmt.Sprintf("lock.tokens[%d].secret", i), t.Secret); err != nil {
			return err
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.locks[o]; ok {
		return api.Errorf(api.CodeLocked, "the %s is locked already", o.Kind)
	}
	now := s.now()
	tokens := make([]Token, 0, len(spec.Tokens))
	for _, t := range spec.Tokens {
		tokens = append(tokens, newToken(t, now))
	}
	return s.commitMetaLocked(o, tokens, slices.Clone(spec.SuggestMeta))
}

// Restore sets an object's lock as a backend kept it, replacing what the store had. A restored lock without tokens
// still locks its object. When the file cannot be written, the lock still holds in memory and the error is returned.
func (s *Store) Restore(l Lock) error {
	if l.Object.Kind == ObjectDaemon && len(l.Tokens) == 0 {
		return s.Unlock(l.Object)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tokens := slices.Clone(l.Tokens)
	if tokens == nil {
		tokens = []Token{}
	}
	err := s.commitAllLocked(map[Object][]Token{l.Object: tokens}, map[Object][]string{l.Object: slices.Clone(l.SuggestMeta)},
		map[Object]uint64{l.Object: l.Revision})
	if err != nil {
		// Fail closed: the lock holds in memory even when the file could not be written.
		s.locks[l.Object] = tokens
		s.setMetaLocked(s.meta, l.Object, slices.Clone(l.SuggestMeta))
		s.revs[l.Object] = l.Revision
		return err
	}
	return nil
}

// Unlock removes an object's lock and every one of its tokens. Unlocking an open object does nothing.
func (s *Store) Unlock(o Object) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.locks[o]; !ok {
		return nil
	}
	return s.commitLocked(o, nil)
}

// Tokens lists an object's tokens without secrets, expired ones included. An open object has none.
func (s *Store) Tokens(o Object) []api.TokenInfo {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := []api.TokenInfo{}
	for _, t := range s.locks[o] {
		out = append(out, t.Info())
	}
	return out
}

// AddToken adds a token to a locked object, or a daemon token. A label in use fails with exists, an open session or
// group with conflict.
func (s *Store) AddToken(o Object, spec api.TokenSpec) (api.TokenInfo, error) {
	if err := spec.Validate(""); err != nil {
		return api.TokenInfo{}, err
	}
	if err := s.checkSecret("secret", spec.Secret); err != nil {
		return api.TokenInfo{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	cur, ok := s.locks[o]
	if !ok && o.Kind != ObjectDaemon {
		return api.TokenInfo{}, api.Errorf(api.CodeNotLocked, "the %s is not locked; lock it first", o.Kind)
	}
	if slices.ContainsFunc(cur, func(t Token) bool { return t.Label == spec.Label }) {
		return api.TokenInfo{}, api.Errorf(api.CodeExists, "a token is labeled %q", spec.Label)
	}
	t := newToken(spec, s.now())
	if err := s.commitLocked(o, append(slices.Clone(cur), t)); err != nil {
		return api.TokenInfo{}, err
	}
	return t.Info(), nil
}

// DeleteToken removes a token. The last unexpired own token of a session or group cannot be removed (conflict):
// unlock the object instead. Removing the last daemon token removes the daemon's tokens altogether.
func (s *Store) DeleteToken(o Object, label string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cur := s.locks[o]
	i := slices.IndexFunc(cur, func(t Token) bool { return t.Label == label })
	if i < 0 {
		return api.Errorf(api.CodeNoToken, "no token labeled %q", label)
	}
	rest := slices.Delete(slices.Clone(cur), i, i+1)
	if o.Kind != ObjectDaemon && cur[i].Role == api.RoleOwn && !cur[i].expired(s.now()) {
		now := s.now()
		if !slices.ContainsFunc(rest, func(t Token) bool { return t.Role == api.RoleOwn && !t.expired(now) }) {
			return api.Errorf(api.CodeLastOwner, "the last own token cannot be removed; unlock instead")
		}
	}
	if o.Kind == ObjectDaemon && len(rest) == 0 {
		rest = nil
	}
	return s.commitLocked(o, rest)
}

// Role returns the highest role an unexpired token of the object grants to the presented secrets, and false when
// none matches.
func (s *Store) Role(o Object, secrets []string) (api.Role, bool) {
	return s.role(o, hashes(secrets))
}

func (s *Store) role(o Object, presented []Hash) (api.Role, bool) {
	now := s.now()
	if o.Kind == ObjectDaemon {
		for _, h := range presented {
			if h.Equal(s.internalHash) {
				return api.RoleOwn, true
			}
		}
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return bestRole(s.locks[o], presented, now)
}

// personRole is role, counting only the tokens not marked as an assistant's.
func (s *Store) personRole(o Object, presented []Hash) (api.Role, bool) {
	if o.Kind == ObjectDaemon {
		for _, h := range presented {
			if h.Equal(s.internalHash) {
				return api.RoleOwn, true
			}
		}
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return bestRoleOf(s.locks[o], presented, s.now(), true)
}

// Check reports whether any presented secret is an unexpired token of any object: the daemon token, or a token of
// a locked session or group. A network layer uses it to refuse requests whose tokens are all wrong before they reach
// the API (netserve's Config.TokenCheck).
func (s *Store) Check(secrets []string) bool { return s.check(hashes(secrets)) }

// Known reports whether a secret is or was a token of this store: valid, expired, or removed while this process
// ran. A presented token that is not known is a guess; a known one that no longer counts is a client that has not
// noticed yet. Token listeners count only guesses toward a client's backoff.
func (s *Store) Known(secret string) bool {
	h := HashSecret(secret)
	if h.Equal(s.internalHash) {
		return true
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	found := false
	for _, tokens := range s.locks {
		for _, t := range tokens {
			if t.Hash.Equal(h) {
				found = true
			}
		}
	}
	_, retired := s.retired[h]
	return found || retired
}

func (s *Store) check(presented []Hash) bool {
	if _, ok := s.role(Daemon(), presented); ok {
		return true
	}
	now := s.now()
	s.mu.RLock()
	defer s.mu.RUnlock()
	found := false
	for _, tokens := range s.locks {
		if _, ok := bestRole(tokens, presented, now); ok {
			found = true
		}
	}
	return found
}

// LockOf returns the object whose tokens decide access to the target: the target's group when it is locked, else
// the target's session when it is locked. It reports false for an open target.
func (s *Store) LockOf(t api.Target) (Object, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if t.Group != "" {
		if _, ok := s.locks[Group(t.Group)]; ok {
			return Group(t.Group), true
		}
	}
	if t.Session != "" {
		if _, ok := s.locks[Session(t.Session)]; ok {
			return Session(t.Session), true
		}
	}
	return Object{}, false
}

// NextExpiry returns the earliest expiry of an unexpired token, and false when no token expires.
func (s *Store) NextExpiry() (time.Time, bool) {
	now := s.now()
	s.mu.RLock()
	defer s.mu.RUnlock()
	var next time.Time
	for _, tokens := range s.locks {
		for _, t := range tokens {
			if !t.Expires.IsZero() && !t.expired(now) && (next.IsZero() || t.Expires.Before(next)) {
				next = t.Expires
			}
		}
	}
	return next, !next.IsZero()
}

// Prune removes expired tokens and reports whether it removed any. A session or group whose tokens all expired
// stays locked. The daemon loses its tokens once all expired.
func (s *Store) Prune() (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	next := map[Object][]Token{}
	for o, tokens := range s.locks {
		if !slices.ContainsFunc(tokens, func(t Token) bool { return t.expired(now) }) {
			continue
		}
		kept := slices.DeleteFunc(slices.Clone(tokens), func(t Token) bool { return t.expired(now) })
		if kept == nil {
			kept = []Token{}
		}
		if o.Kind == ObjectDaemon && len(kept) == 0 {
			kept = nil
		}
		next[o] = kept
	}
	if len(next) == 0 {
		return false, nil
	}
	return true, s.commitManyLocked(next, nil)
}

// Retain drops the locks of sessions and groups that keep reports false for, such as sessions a restarted manager
// did not find again. The daemon's tokens stay.
func (s *Store) Retain(keep func(Object) bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := map[Object][]Token{}
	for o := range s.locks {
		if o.Kind != ObjectDaemon && !keep(o) {
			next[o] = nil
		}
	}
	if len(next) == 0 {
		return nil
	}
	return s.commitManyLocked(next, nil)
}

// commitLocked sets one object's tokens (nil removes its lock), writing the file first so memory and file never
// disagree.
func (s *Store) commitLocked(o Object, tokens []Token) error {
	return s.commitManyLocked(map[Object][]Token{o: tokens}, nil)
}

// commitMetaLocked sets one object's tokens and its suggest meta allowlist.
func (s *Store) commitMetaLocked(o Object, tokens []Token, meta []string) error {
	return s.commitManyLocked(map[Object][]Token{o: tokens}, map[Object][]string{o: meta})
}

func (s *Store) commitManyLocked(changes map[Object][]Token, metaChanges map[Object][]string) error {
	return s.commitAllLocked(changes, metaChanges, nil)
}

// commitAllLocked applies changes like commitManyLocked. Every changed object gets a new revision above its old one,
// or the one revs names for it (Restore).
func (s *Store) commitAllLocked(changes map[Object][]Token, metaChanges map[Object][]string, revs map[Object]uint64) error {
	next := make(map[Object][]Token, len(s.locks)+len(changes))
	nextMeta := make(map[Object][]string, len(s.meta)+len(metaChanges))
	nextRevs := make(map[Object]uint64, len(s.revs)+len(changes))
	for o, t := range s.locks {
		next[o] = t
	}
	for o, m := range s.meta {
		nextMeta[o] = m
	}
	for o, r := range s.revs {
		nextRevs[o] = r
	}
	for o, m := range metaChanges {
		s.setMetaLocked(nextMeta, o, m)
	}
	// A wall-clock revision keeps growing across an unlock and a new lock, and across a token file that was lost.
	now := uint64(max(s.now().UnixNano(), 0))
	for o, t := range changes {
		if t == nil {
			delete(next, o)
			delete(nextMeta, o)
			delete(nextRevs, o)
			continue
		}
		next[o] = t
		if r, ok := revs[o]; ok {
			nextRevs[o] = r
		} else {
			nextRevs[o] = max(s.revs[o]+1, now)
		}
	}
	if err := s.write(next, nextMeta, nextRevs); err != nil {
		return api.Errorf(api.CodeInternal, "saving the tokens failed: %v", err)
	}
	for o := range changes {
		for _, t := range s.locks[o] {
			if !slices.ContainsFunc(next[o], func(n Token) bool { return n.Hash == t.Hash }) {
				if len(s.retired) >= maxRetired {
					clear(s.retired)
				}
				s.retired[t.Hash] = struct{}{}
			}
		}
	}
	s.locks, s.meta, s.revs = next, nextMeta, nextRevs
	return nil
}

func (s *Store) setMetaLocked(m map[Object][]string, o Object, meta []string) {
	if len(meta) == 0 {
		delete(m, o)
	} else {
		m[o] = meta
	}
}

// fileLock and fileToken are the token file's format.
type tokenFile struct {
	Version int        `json:"version"`
	Locks   []fileLock `json:"locks"`
}

type fileLock struct {
	Kind        ObjectKind  `json:"kind"`
	Name        string      `json:"name,omitzero"`
	Tokens      []fileToken `json:"tokens"`
	SuggestMeta []string    `json:"suggest_meta,omitzero"`
	Revision    uint64      `json:"revision,omitzero"`
}

type fileToken struct {
	Label   string    `json:"label"`
	Role    api.Role  `json:"role"`
	SHA256  string    `json:"sha256"`
	Created time.Time `json:"created"`
	Expires time.Time `json:"expires,omitzero"`
	// Assistant marks an assistant's token.
	Assistant bool `json:"assistant,omitzero"`
}

func (s *Store) write(locks map[Object][]Token, meta map[Object][]string, revs map[Object]uint64) error {
	if s.path == "" {
		return nil
	}
	f := tokenFile{Version: fileVersion, Locks: []fileLock{}}
	objs := make([]Object, 0, len(locks))
	for o := range locks {
		objs = append(objs, o)
	}
	slices.SortFunc(objs, func(a, b Object) int {
		if c := bytes.Compare([]byte(a.Kind), []byte(b.Kind)); c != 0 {
			return c
		}
		return bytes.Compare([]byte(a.Name), []byte(b.Name))
	})
	for _, o := range objs {
		fl := fileLock{Kind: o.Kind, Name: o.Name, Tokens: []fileToken{}, SuggestMeta: meta[o], Revision: revs[o]}
		for _, t := range locks[o] {
			fl.Tokens = append(fl.Tokens, fileToken{Label: t.Label, Role: t.Role, SHA256: t.Hash.String(),
				Created: t.Created, Expires: t.Expires, Assistant: t.Assistant})
		}
		f.Locks = append(f.Locks, fl)
	}
	data, err := json.Marshal(f)
	if err != nil {
		return err
	}
	return writeFileAtomic(s.path, data)
}

func (s *Store) decode(data []byte) error {
	var f tokenFile
	if err := json.Unmarshal(data, &f); err != nil {
		return err
	}
	if f.Version != fileVersion {
		return fmt.Errorf("unknown format version %d", f.Version)
	}
	for _, fl := range f.Locks {
		o := Object{Kind: fl.Kind, Name: fl.Name}
		switch {
		case o.Kind == ObjectDaemon && o.Name == "":
		case (o.Kind == ObjectSession || o.Kind == ObjectGroup) && o.Name != "":
		default:
			s.log.Warn("the token file names an object this version does not know; its tokens are dropped",
				"kind", fl.Kind)
			continue
		}
		tokens := []Token{}
		for _, ft := range fl.Tokens {
			h, err := ParseHash(ft.SHA256)
			if err != nil {
				return fmt.Errorf("token %q of %s: %w", ft.Label, o, err)
			}
			if ft.Role.Rank() == 0 {
				// A reader that does not understand a role drops the token; the object stays locked.
				s.log.Warn("the token file has a token with a role this version does not know; it is dropped",
					"object", o.String(), "label", ft.Label, "role", ft.Role)
				continue
			}
			tokens = append(tokens, Token{Label: ft.Label, Role: ft.Role, Hash: h, Created: ft.Created,
				Expires: ft.Expires, Assistant: ft.Assistant})
		}
		if o.Kind == ObjectDaemon && len(tokens) == 0 {
			continue
		}
		s.locks[o] = tokens
		s.setMetaLocked(s.meta, o, fl.SuggestMeta)
		s.revs[o] = fl.Revision
	}
	return nil
}

// writeFileAtomic replaces the file at path with data (mode 0600) through a temporary file in the same directory,
// so a crash leaves either the old or the new content.
func writeFileAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	var rnd [8]byte
	_, _ = rand.Read(rnd[:])
	tmp := filepath.Join(dir, fmt.Sprintf(".%s.%x.tmp", filepath.Base(path), rnd))
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, path)
	}
	if err != nil {
		_ = os.Remove(tmp)
	}
	return err
}

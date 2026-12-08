package netserve

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// File names of the generated certificate and key inside Config.StateDir.
const (
	CertFileName = "cert.pem"
	KeyFileName  = "key.pem"
)

const (
	certLifetime = 2 * 365 * 24 * time.Hour
	certRenew    = 30 * 24 * time.Hour // reissue a generated certificate that expires sooner than this
	certRecheck  = 30 * time.Second    // how often configured certificate files are checked for changes
)

// Pin returns the pin of a certificate: "sha256:" and the hex SHA-256 of its SubjectPublicKeyInfo, the form
// client.Target.Pin and the remotes store take. The pin names the key, so it survives reissuing the certificate.
func Pin(cert *x509.Certificate) string {
	sum := sha256.Sum256(cert.RawSubjectPublicKeyInfo)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// serverTLS returns the TLS configuration of a network listener: TLS 1.3 only, the post-quantum hybrid
// X25519MLKEM768 key exchange preferred (X25519 stays as a fallback for clients without it), HTTP/1.1 only, and no
// session tickets, so every connection runs a fresh key exchange.
func serverTLS(get func(*tls.ClientHelloInfo) (*tls.Certificate, error), auth tls.ClientAuthType, cas *x509.CertPool) *tls.Config {
	return &tls.Config{
		MinVersion:             tls.VersionTLS13,
		CurvePreferences:       []tls.CurveID{tls.X25519MLKEM768, tls.X25519},
		NextProtos:             []string{"http/1.1"},
		SessionTicketsDisabled: true,
		GetCertificate:         get,
		ClientAuth:             auth,
		ClientCAs:              cas,
	}
}

// certSource serves the certificate of a listener. Configured files are reloaded when they change, so a renewed
// certificate takes effect without a restart; a broken renewal keeps the previous certificate.
type certSource struct {
	certFile, keyFile string
	now               func() time.Time
	log               *slog.Logger

	mu      sync.Mutex
	cert    *tls.Certificate
	stamp   string // modification times and sizes of the loaded files
	checked time.Time
}

func newCertSource(certFile, keyFile string, now func() time.Time, log *slog.Logger) (*certSource, error) {
	s := &certSource{certFile: certFile, keyFile: keyFile, now: now, log: log}
	stamp, err := fileStamp(certFile, keyFile)
	if err != nil {
		return nil, err
	}
	cert, err := loadPair(certFile, keyFile)
	if err != nil {
		return nil, err
	}
	s.cert, s.stamp, s.checked = cert, stamp, now()
	return s, nil
}

func (s *certSource) get(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if now := s.now(); now.Sub(s.checked) >= certRecheck {
		s.checked = now
		s.reload()
	}
	return s.cert, nil
}

// reload loads the files again when they changed since the last load.
func (s *certSource) reload() {
	stamp, err := fileStamp(s.certFile, s.keyFile)
	if err != nil || stamp == s.stamp {
		return
	}
	cert, err := loadPair(s.certFile, s.keyFile)
	if err != nil {
		s.log.Warn("the changed certificate files do not load; keeping the previous certificate", "cert", s.certFile,
			"err", err)
		return
	}
	s.cert, s.stamp = cert, stamp
	s.log.Info("reloaded the TLS certificate", "cert", s.certFile, "pin", Pin(cert.Leaf))
}

// leaf returns the certificate currently served.
func (s *certSource) leaf() *x509.Certificate {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cert.Leaf
}

func fileStamp(paths ...string) (string, error) {
	var b strings.Builder
	for _, p := range paths {
		fi, err := os.Stat(p)
		if err != nil {
			return "", err
		}
		fmt.Fprintf(&b, "%d/%d;", fi.ModTime().UnixNano(), fi.Size())
	}
	return b.String(), nil
}

func loadPair(certFile, keyFile string) (*tls.Certificate, error) {
	cert, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return nil, fmt.Errorf("netserve: loading the certificate %s and key %s: %w", certFile, keyFile, err)
	}
	return &cert, nil // Go fills cert.Leaf
}

// ensureCert returns the paths of the generated certificate in dir, creating a fresh ECDSA P-256 key and
// self-signed certificate on first use. Later calls reuse the key, so the pin stays the same; the certificate is
// reissued with that key when it expires within 30 days or lacks one of names. The key file is written with mode
// 0600 and the directory with 0700.
func ensureCert(dir string, names []string, now time.Time, log *slog.Logger) (certFile, keyFile string, err error) {
	if dir == "" {
		return "", "", errors.New("netserve: a generated certificate needs a state directory (Config.StateDir)")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", "", fmt.Errorf("netserve: creating the state directory: %w", err)
	}
	certFile, keyFile = filepath.Join(dir, CertFileName), filepath.Join(dir, KeyFileName)
	key, err := readKey(keyFile)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		key, err = ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			return "", "", fmt.Errorf("netserve: generating a key: %w", err)
		}
		der, err := x509.MarshalPKCS8PrivateKey(key)
		if err != nil {
			return "", "", err
		}
		if err := writeFileAtomic(keyFile, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})); err != nil {
			return "", "", err
		}
		log.Info("generated a TLS key", "key", keyFile)
	case err != nil:
		return "", "", err
	}
	if cert, err := readCert(certFile); err == nil && certFits(cert, key, names, now) {
		return certFile, keyFile, nil
	}
	der, err := selfSigned(key, names, now)
	if err != nil {
		return "", "", err
	}
	if err := writeFileAtomic(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})); err != nil {
		return "", "", err
	}
	log.Info("issued a self-signed TLS certificate", "cert", certFile, "names", names)
	return certFile, keyFile, nil
}

func readKey(path string) (*ecdsa.PrivateKey, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	b, _ := pem.Decode(data)
	if b == nil || b.Type != "PRIVATE KEY" {
		return nil, fmt.Errorf("netserve: %s holds no PKCS #8 private key", path)
	}
	k, err := x509.ParsePKCS8PrivateKey(b.Bytes)
	if err != nil {
		return nil, fmt.Errorf("netserve: parsing %s: %w", path, err)
	}
	ek, ok := k.(*ecdsa.PrivateKey)
	if !ok {
		return nil, fmt.Errorf("netserve: %s is not an ECDSA key", path)
	}
	return ek, nil
}

func readCert(path string) (*x509.Certificate, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	b, _ := pem.Decode(data)
	if b == nil || b.Type != "CERTIFICATE" {
		return nil, fmt.Errorf("netserve: %s holds no certificate", path)
	}
	return x509.ParseCertificate(b.Bytes)
}

// certFits reports whether a generated certificate can be served again: it belongs to key, stays valid for the
// renewal margin, and covers every name.
func certFits(cert *x509.Certificate, key *ecdsa.PrivateKey, names []string, now time.Time) bool {
	pub, ok := cert.PublicKey.(*ecdsa.PublicKey)
	if !ok || !pub.Equal(&key.PublicKey) || now.Before(cert.NotBefore) || cert.NotAfter.Sub(now) < certRenew {
		return false
	}
	for _, n := range names {
		if ip := net.ParseIP(n); ip != nil {
			if !slices.ContainsFunc(cert.IPAddresses, ip.Equal) {
				return false
			}
		} else if !slices.Contains(cert.DNSNames, n) {
			return false
		}
	}
	return true
}

func selfSigned(key *ecdsa.PrivateKey, names []string, now time.Time) ([]byte, error) {
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	if err != nil {
		return nil, err
	}
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: "wisp"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(certLifetime),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
	}
	for _, n := range names {
		if ip := net.ParseIP(n); ip != nil {
			tmpl.IPAddresses = append(tmpl.IPAddresses, ip)
		} else {
			tmpl.DNSNames = append(tmpl.DNSNames, n)
		}
	}
	return x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
}

// writeFileAtomic writes data to path with mode 0600 through a temporary file, so a crash never leaves half a key.
func writeFileAtomic(path string, data []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return fmt.Errorf("netserve: writing %s: %w", path, err)
	}
	tmp := f.Name()
	defer os.Remove(tmp) // fails harmlessly after the rename
	if err := f.Chmod(0o600); err != nil && !isUnsupported(err) {
		f.Close()
		return fmt.Errorf("netserve: writing %s: %w", path, err)
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return fmt.Errorf("netserve: writing %s: %w", path, err)
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return fmt.Errorf("netserve: writing %s: %w", path, err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("netserve: writing %s: %w", path, err)
	}
	if err := os.Rename(tmp, path); err != nil {
		return fmt.Errorf("netserve: writing %s: %w", path, err)
	}
	return nil
}

// isUnsupported reports a Chmod that the platform does not offer (Windows ignores most mode bits but may fail).
func isUnsupported(err error) bool {
	return errors.Is(err, errors.ErrUnsupported)
}

package script

import (
	"crypto"
	"crypto/md5"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"hash"
	"strings"

	"github.com/dop251/goja"
)

// ---- Pure-Go Asymmetric RSA & Sign ----

type asymmetricCryptoCompat struct {
	transformation string
	pub            *rsa.PublicKey
	priv           *rsa.PrivateKey
	usePublicKey   bool
}

func newAsymmetricCryptoCompat(transformation string) map[string]any {
	st := &asymmetricCryptoCompat{
		transformation: strings.ToUpper(strings.TrimSpace(transformation)),
		usePublicKey:   true,
	}
	return map[string]any{
		"setPublicKey": func(key any) any {
			st.pub, _ = parseRSAPublicKey(key)
			return nil
		},
		"setPrivateKey": func(key any) any {
			if priv, err := parseRSAPrivateKey(key); err == nil {
				st.priv = priv
				if st.pub == nil {
					st.pub = &priv.PublicKey
				}
			}
			return nil
		},
		"setUsePublicKey": func(v bool) { st.usePublicKey = v },
		"encrypt": func(data any, usePub ...bool) []byte {
			up := st.usePublicKey
			if len(usePub) > 0 {
				up = usePub[0]
			}
			b, _ := st.encryptBytes(bytesFromJS(data), up)
			return b
		},
		"encryptBase64": func(data any, usePub ...bool) string {
			up := st.usePublicKey
			if len(usePub) > 0 {
				up = usePub[0]
			}
			b, err := st.encryptBytes(bytesFromJS(data), up)
			if err != nil {
				return ""
			}
			return base64.StdEncoding.EncodeToString(b)
		},
		"encryptHex": func(data any, usePub ...bool) string {
			up := st.usePublicKey
			if len(usePub) > 0 {
				up = usePub[0]
			}
			b, err := st.encryptBytes(bytesFromJS(data), up)
			if err != nil {
				return ""
			}
			return hex.EncodeToString(b)
		},
		"decrypt": func(data any, usePub ...bool) []byte {
			up := false
			if len(usePub) > 0 {
				up = usePub[0]
			}
			b, _ := st.decryptBytes(decodeSymmetricInput(data), up)
			return b
		},
		"decryptStr": func(data any, usePub ...bool) string {
			up := false
			if len(usePub) > 0 {
				up = usePub[0]
			}
			b, _ := st.decryptBytes(decodeSymmetricInput(data), up)
			return string(b)
		},
		"decryptStrFromBase64": func(data string, usePub ...bool) string {
			raw := decodeBase64Bytes(data)
			up := false
			if len(usePub) > 0 {
				up = usePub[0]
			}
			b, _ := st.decryptBytes(raw, up)
			return string(b)
		},
		"decryptStrFromHex": func(data string, usePub ...bool) string {
			raw, _ := hex.DecodeString(strings.TrimSpace(data))
			up := false
			if len(usePub) > 0 {
				up = usePub[0]
			}
			b, _ := st.decryptBytes(raw, up)
			return string(b)
		},
	}
}

func (a *asymmetricCryptoCompat) isOAEP() bool {
	return strings.Contains(a.transformation, "OAEP")
}

func (a *asymmetricCryptoCompat) oaepHash() hash.Hash {
	if strings.Contains(a.transformation, "SHA-256") || strings.Contains(a.transformation, "SHA256") {
		return sha256.New()
	}
	if strings.Contains(a.transformation, "SHA-512") || strings.Contains(a.transformation, "SHA512") {
		return sha512.New()
	}
	return sha1.New()
}

func (a *asymmetricCryptoCompat) encryptBytes(plain []byte, usePub bool) ([]byte, error) {
	if !usePub {
		return nil, errors.New("private key encryption is not supported")
	}
	if a.pub == nil {
		return nil, errors.New("rsa public key not set")
	}
	if err := checkRSAPublicKey(a.pub); err != nil {
		return nil, err
	}
	if a.isOAEP() {
		return rsa.EncryptOAEP(a.oaepHash(), rand.Reader, a.pub, plain, nil)
	}
	return rsa.EncryptPKCS1v15(rand.Reader, a.pub, plain)
}

func (a *asymmetricCryptoCompat) decryptBytes(ct []byte, usePub bool) ([]byte, error) {
	if usePub {
		return nil, errors.New("public key decryption is not supported")
	}
	if a.priv == nil {
		return nil, errors.New("rsa private key not set")
	}
	if a.isOAEP() {
		return rsa.DecryptOAEP(a.oaepHash(), rand.Reader, a.priv, ct, nil)
	}
	return rsa.DecryptPKCS1v15(rand.Reader, a.priv, ct)
}

type rsaSignCompat struct {
	alg  string
	pub  *rsa.PublicKey
	priv *rsa.PrivateKey
	data []byte
}

func newSignCompat(alg string, runCtx evalContext, vm *goja.Runtime) map[string]any {
	st := &rsaSignCompat{alg: strings.ToUpper(strings.TrimSpace(alg))}
	return map[string]any{
		"setPrivateKey": func(key any) {
			if priv, err := parseRSAPrivateKey(key); err == nil {
				st.priv = priv
				if st.pub == nil {
					st.pub = &priv.PublicKey
				}
			}
		},
		"setPublicKey": func(key any) {
			st.pub, _ = parseRSAPublicKey(key)
		},
		"update": func(v any) {
			if runCtx.ctx != nil {
				if err := runCtx.ctx.Err(); err != nil {
					throwJS(vm, err)
				}
			}
			data := bytesFromJSVMCtx(runCtx.ctx, vm, v)
			if len(st.data)+len(data) > maxJSAllocBytes {
				throwJS(vm, fmt.Errorf("%w: sign update exceeds %d bytes", ErrScriptFailed, maxJSAllocBytes))
			}
			if err := runCtx.acquireBytes(int64(len(data))); err != nil {
				throwJS(vm, err)
			}
			st.data = append(st.data, data...)
		},
		"sign": func() []byte {
			sig, _ := st.sign()
			return sig
		},
		"signBase64": func() string {
			sig, err := st.sign()
			if err != nil {
				return ""
			}
			return base64.StdEncoding.EncodeToString(sig)
		},
		"signHex": func() string {
			sig, err := st.sign()
			if err != nil {
				return ""
			}
			return hex.EncodeToString(sig)
		},
		"verify": func(sig any) bool {
			return st.verify(bytesFromJS(sig))
		},
		"verifyBase64": func(sig string) bool {
			return st.verify(decodeBase64Bytes(sig))
		},
		"verifyHex": func(sig string) bool {
			raw, err := hex.DecodeString(strings.TrimSpace(sig))
			return err == nil && st.verify(raw)
		},
	}
}

func (s *rsaSignCompat) hashAlg() (crypto.Hash, []byte, error) {
	switch strings.NewReplacer("-", "", "_", "").Replace(s.alg) {
	case "SHA256WITHRSA":
		h := sha256.Sum256(s.data)
		return crypto.SHA256, h[:], nil
	case "SHA1WITHRSA":
		h := sha1.Sum(s.data)
		return crypto.SHA1, h[:], nil
	case "MD5WITHRSA":
		h := md5.Sum(s.data)
		return crypto.MD5, h[:], nil
	case "SHA512WITHRSA":
		h := sha512.Sum512(s.data)
		return crypto.SHA512, h[:], nil
	default:
		return 0, nil, fmt.Errorf("unsupported sign algorithm %s", s.alg)
	}
}

func (s *rsaSignCompat) sign() ([]byte, error) {
	if s.priv == nil {
		return nil, errors.New("private key not set")
	}
	if err := checkRSAPublicKey(&s.priv.PublicKey); err != nil {
		return nil, err
	}
	h, sum, err := s.hashAlg()
	if err != nil {
		return nil, err
	}
	return rsa.SignPKCS1v15(rand.Reader, s.priv, h, sum)
}

func (s *rsaSignCompat) verify(sig []byte) bool {
	if s.pub == nil || len(sig) == 0 {
		return false
	}
	h, sum, err := s.hashAlg()
	if err != nil {
		return false
	}
	return rsa.VerifyPKCS1v15(s.pub, h, sum, sig) == nil
}

func decodeKeyDER(raw any) []byte {
	if s, ok := raw.(string); ok {
		s = strings.TrimSpace(s)
		if block, _ := pem.Decode([]byte(s)); block != nil {
			return block.Bytes
		}
		if b := decodeBase64Bytes(s); len(b) > 0 {
			return b
		}
	}
	return bytesFromJS(raw)
}

// maxRSABits bounds RSA work JS can trigger synchronously: a huge modulus
// makes sign/decrypt occupy a worker slot far beyond the JS timeout, which
// cannot interrupt native crypto (F-46).
const maxRSABits = 4096

func checkRSAPublicKey(pub *rsa.PublicKey) error {
	if pub == nil || pub.N == nil {
		return errors.New("invalid RSA public key")
	}
	if bits := pub.N.BitLen(); bits > maxRSABits {
		return fmt.Errorf("rsa modulus %d bits exceeds %d bit limit", bits, maxRSABits)
	}
	if pub.E < 3 || pub.E > 1<<31-1 || pub.E%2 == 0 {
		return errors.New("invalid RSA public exponent")
	}
	return nil
}

func parseRSAPublicKey(raw any) (*rsa.PublicKey, error) {
	der := decodeKeyDER(raw)
	if len(der) == 0 {
		return nil, errors.New("empty public key")
	}
	if len(der) > 16<<10 {
		return nil, errors.New("RSA public key too large")
	}
	if pubAny, err := x509.ParsePKIXPublicKey(der); err == nil {
		if pub, ok := pubAny.(*rsa.PublicKey); ok {
			if err := checkRSAPublicKey(pub); err != nil {
				return nil, err
			}
			return pub, nil
		}
	}
	if pub, err := x509.ParsePKCS1PublicKey(der); err == nil {
		if err := checkRSAPublicKey(pub); err != nil {
			return nil, err
		}
		return pub, nil
	}
	return nil, errors.New("invalid RSA public key")
}

func parseRSAPrivateKey(raw any) (*rsa.PrivateKey, error) {
	der := decodeKeyDER(raw)
	if len(der) == 0 {
		return nil, errors.New("empty private key")
	}
	if len(der) > 32<<10 {
		return nil, errors.New("RSA private key too large")
	}
	check := func(priv *rsa.PrivateKey) (*rsa.PrivateKey, error) {
		if err := checkRSAPublicKey(&priv.PublicKey); err != nil {
			return nil, err
		}
		for _, prime := range priv.Primes {
			if prime == nil || prime.BitLen() > maxRSABits {
				return nil, errors.New("rsa prime exceeds bit limit")
			}
		}
		return priv, nil
	}
	if priv, err := x509.ParsePKCS1PrivateKey(der); err == nil {
		return check(priv)
	}
	if privAny, err := x509.ParsePKCS8PrivateKey(der); err == nil {
		if priv, ok := privAny.(*rsa.PrivateKey); ok {
			return check(priv)
		}
	}
	return nil, errors.New("invalid RSA private key")
}

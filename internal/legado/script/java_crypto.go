package script

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/des"
	"crypto/hmac"
	"crypto/md5"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"strings"
)

func digestBytes(data []byte, algorithm string) []byte {
	normalized := strings.NewReplacer("-", "", "_", "", " ", "").Replace(strings.ToUpper(algorithm))
	switch normalized {
	case "MD5":
		s := md5.Sum(data)
		return s[:]
	case "SHA1":
		s := sha1.Sum(data)
		return s[:]
	case "SHA224":
		s := sha256.Sum224(data)
		return s[:]
	case "SHA256":
		s := sha256.Sum256(data)
		return s[:]
	case "SHA384":
		s := sha512.Sum384(data)
		return s[:]
	case "SHA512":
		s := sha512.Sum512(data)
		return s[:]
	default:
		return nil
	}
}

func digestHex(data, algorithm string) string {
	b := digestBytes([]byte(data), algorithm)
	if b == nil {
		return ""
	}
	return hex.EncodeToString(b)
}

func digestBase64Str(data, algorithm string) string {
	b := digestBytes([]byte(data), algorithm)
	if b == nil {
		return ""
	}
	return base64.StdEncoding.EncodeToString(b)
}

func hmacHex(data, algorithm, key string) string {
	return hex.EncodeToString(hmacBytes([]byte(data), algorithm, []byte(key)))
}

func hmacBytes(data []byte, algorithm string, key []byte) []byte {
	normalized := strings.ToLower(strings.ReplaceAll(algorithm, "-", ""))
	var mac hash.Hash
	switch normalized {
	case "hmacmd5", "md5":
		mac = hmac.New(md5.New, key)
	case "hmacsha1", "sha1":
		mac = hmac.New(sha1.New, key)
	case "hmacsha256", "sha256":
		mac = hmac.New(sha256.New, key)
	case "hmacsha384", "sha384":
		mac = hmac.New(sha512.New384, key)
	case "hmacsha512", "sha512":
		mac = hmac.New(sha512.New, key)
	default:
		mac = hmac.New(sha256.New, key)
	}
	_, _ = mac.Write(data)
	return mac.Sum(nil)
}

// ---- Symmetric Crypto ----

type javaCipherCompat struct {
	transformation string
	mode           int
	key            []byte
	iv             []byte
}

func (c *javaCipherCompat) init(mode int, keySpec any, ivSpec ...any) {
	c.mode = mode
	c.key = bytesFromJS(keySpec)
	if len(ivSpec) > 0 {
		c.iv = bytesFromJS(ivSpec[0])
	}
}

func (c *javaCipherCompat) doFinal(value any) any {
	if c.mode == 1 {
		encoded, err := encryptSymmetricBytes(bytesFromJS(value), c.transformation, c.key, c.iv)
		if err != nil {
			return []byte(nil)
		}
		return encoded
	}
	decoded, err := decryptSymmetricBytes(bytesFromJS(value), c.transformation, c.key, c.iv)
	if err != nil {
		return ""
	}
	return string(decoded)
}

type javaMacCompat struct {
	algorithm string
	key       []byte
}

func (m *javaMacCompat) init(keySpec any) { m.key = bytesFromJS(keySpec) }
func (m *javaMacCompat) doFinal(value any) []byte {
	return hmacBytes(bytesFromJS(value), m.algorithm, m.key)
}

type symmetricCryptoCompat struct {
	transformation string
	key            []byte
	iv             []byte
}

func newSymmetricCryptoCompat(transformation string, key, iv any) map[string]any {
	state := &symmetricCryptoCompat{
		transformation: strings.TrimSpace(transformation),
		key:            bytesFromJS(key),
		iv:             bytesFromJS(iv),
	}
	return map[string]any{
		"decrypt":       state.decrypt,
		"decryptStr":    state.decryptStr,
		"encrypt":       state.encrypt,
		"encryptBase64": state.encryptBase64,
		"encryptHex":    state.encryptHex,
	}
}

func (c *symmetricCryptoCompat) decrypt(value any) []byte {
	plain, err := decryptSymmetricBytes(decodeSymmetricInput(value), c.transformation, c.key, c.iv)
	if err != nil {
		return nil
	}
	return plain
}

func (c *symmetricCryptoCompat) decryptStr(value any) string {
	plain, err := decryptSymmetricBytes(decodeSymmetricInput(value), c.transformation, c.key, c.iv)
	if err != nil {
		return ""
	}
	return string(plain)
}

func (c *symmetricCryptoCompat) encrypt(value any) []byte {
	ct, err := encryptSymmetricBytes(bytesFromJS(value), c.transformation, c.key, c.iv)
	if err != nil {
		return nil
	}
	return ct
}

func (c *symmetricCryptoCompat) encryptBase64(value any) string {
	if ct := c.encrypt(value); ct != nil {
		return base64.StdEncoding.EncodeToString(ct)
	}
	return ""
}

func (c *symmetricCryptoCompat) encryptHex(value any) string {
	if ct := c.encrypt(value); ct != nil {
		return hex.EncodeToString(ct)
	}
	return ""
}

func decodeSymmetricInput(value any) []byte {
	if s, ok := value.(string); ok {
		if decoded, err := base64.StdEncoding.DecodeString(strings.TrimSpace(s)); err == nil {
			return decoded
		}
		if decoded, err := hex.DecodeString(strings.TrimSpace(s)); err == nil {
			return decoded
		}
		return []byte(s)
	}
	return bytesFromJS(value)
}

func encryptSymmetricBytes(plain []byte, transformation string, key, iv []byte) ([]byte, error) {
	block, algorithm, err := newSymmetricBlock(transformation, key)
	if err != nil {
		return nil, err
	}
	modeName, paddingName := parseSymmetricTransformation(transformation, defaultModeForAlgorithm(algorithm), "PKCS5PADDING")
	switch paddingName {
	case "PKCS5PADDING", "PKCS7PADDING":
		plain = pkcs7Pad(plain, block.BlockSize())
	case "NOPADDING":
		if len(plain)%block.BlockSize() != 0 {
			return nil, errors.New("invalid plaintext length")
		}
	default:
		return nil, fmt.Errorf("unsupported symmetric padding %s", paddingName)
	}
	cipherText := make([]byte, len(plain))
	switch modeName {
	case "ECB":
		for start := 0; start < len(plain); start += block.BlockSize() {
			block.Encrypt(cipherText[start:start+block.BlockSize()], plain[start:start+block.BlockSize()])
		}
	case "CBC":
		if len(iv) != block.BlockSize() {
			return nil, errors.New("invalid iv length")
		}
		cipher.NewCBCEncrypter(block, iv).CryptBlocks(cipherText, plain)
	default:
		return nil, fmt.Errorf("unsupported symmetric mode %s", modeName)
	}
	return cipherText, nil
}

func decryptSymmetricBytes(cipherText []byte, transformation string, key, iv []byte) ([]byte, error) {
	block, algorithm, err := newSymmetricBlock(transformation, key)
	if err != nil {
		return nil, err
	}
	modeName, paddingName := parseSymmetricTransformation(transformation, defaultModeForAlgorithm(algorithm), "PKCS5PADDING")
	if len(cipherText)%block.BlockSize() != 0 {
		return nil, errors.New("invalid ciphertext length")
	}
	plain := make([]byte, len(cipherText))
	switch modeName {
	case "ECB":
		for start := 0; start < len(cipherText); start += block.BlockSize() {
			block.Decrypt(plain[start:start+block.BlockSize()], cipherText[start:start+block.BlockSize()])
		}
	case "CBC":
		if len(iv) != block.BlockSize() {
			return nil, errors.New("invalid iv length")
		}
		cipher.NewCBCDecrypter(block, iv).CryptBlocks(plain, cipherText)
	default:
		return nil, fmt.Errorf("unsupported symmetric mode %s", modeName)
	}
	switch paddingName {
	case "PKCS5PADDING", "PKCS7PADDING":
		return pkcs7Unpad(plain, block.BlockSize())
	case "NOPADDING":
		return plain, nil
	default:
		return nil, fmt.Errorf("unsupported symmetric padding %s", paddingName)
	}
}

func newSymmetricBlock(transformation string, key []byte) (cipher.Block, string, error) {
	parts := strings.Split(strings.ToUpper(strings.TrimSpace(transformation)), "/")
	alg := "AES"
	if len(parts) > 0 && parts[0] != "" {
		alg = parts[0]
	}
	switch alg {
	case "AES":
		b, err := aes.NewCipher(key)
		return b, alg, err
	case "DES":
		b, err := des.NewCipher(key)
		return b, alg, err
	case "DESEDE", "3DES", "TRIPLEDES":
		b, err := des.NewTripleDESCipher(key)
		return b, alg, err
	default:
		return nil, alg, fmt.Errorf("unsupported symmetric algorithm %s", alg)
	}
}

func defaultModeForAlgorithm(alg string) string {
	if alg == "AES" {
		return "CBC"
	}
	return "ECB"
}

func parseSymmetricTransformation(transformation, defMode, defPad string) (string, string) {
	parts := strings.Split(strings.ToUpper(strings.TrimSpace(transformation)), "/")
	mode, pad := defMode, defPad
	if len(parts) >= 2 && parts[1] != "" {
		mode = parts[1]
	}
	if len(parts) >= 3 && parts[2] != "" {
		pad = parts[2]
	}
	return mode, pad
}

func pkcs7Pad(data []byte, blockSize int) []byte {
	padding := blockSize - len(data)%blockSize
	if padding == 0 {
		padding = blockSize
	}
	out := make([]byte, len(data)+padding)
	copy(out, data)
	for i := len(data); i < len(out); i++ {
		out[i] = byte(padding)
	}
	return out
}

func pkcs7Unpad(data []byte, blockSize int) ([]byte, error) {
	if len(data) == 0 || len(data)%blockSize != 0 {
		return nil, errors.New("invalid padded data")
	}
	padding := int(data[len(data)-1])
	if padding == 0 || padding > blockSize || padding > len(data) {
		return nil, errors.New("invalid padding")
	}
	for _, value := range data[len(data)-padding:] {
		if int(value) != padding {
			return nil, errors.New("invalid padding")
		}
	}
	return data[:len(data)-padding], nil
}

func aesBase64DecodeToString(data, key, transformation, iv string) (string, error) {
	plain, err := decryptSymmetricBytes(decodeSymmetricInput(data), transformation, []byte(key), []byte(iv))
	if err != nil {
		return "", err
	}
	return string(plain), nil
}

func aesEncodeToBase64String(data, key, transformation, iv string) (string, error) {
	ct, err := encryptSymmetricBytes([]byte(data), transformation, []byte(key), []byte(iv))
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(ct), nil
}

func desEncodeToBase64String(data, key, transformation, iv string) (string, error) {
	return aesEncodeToBase64String(data, key, transformation, iv)
}

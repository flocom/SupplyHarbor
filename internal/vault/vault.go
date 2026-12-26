// Package vault garde la clé de chiffrement et chiffre les secrets de la base.
package vault

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// KeyFile est le nom du fichier de clé dans /data.
const KeyFile = "cle-secrete.txt"

// ErrMissing : le fichier de clé n'existe pas.
var ErrMissing = errors.New("fichier de clé absent")

// Vault chiffre et déchiffre avec la clé du fichier.
type Vault struct {
	key  []byte
	aead cipher.AEAD
}

// Load lit la clé existante.
func Load(dir string) (*Vault, error) {
	path := filepath.Join(dir, KeyFile)
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrMissing
	}
	if err != nil {
		return nil, fmt.Errorf("lecture de la clé : %w", err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		return nil, fmt.Errorf("droits de la clé : %w", err)
	}
	return Parse(string(raw))
}

// Parse lit une clé écrite en hexadécimal.
func Parse(text string) (*Vault, error) {
	key, err := hex.DecodeString(strings.TrimSpace(text))
	if err != nil || len(key) != 32 {
		return nil, errors.New("clé illisible : 64 caractères hexadécimaux attendus")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &Vault{key: key, aead: aead}, nil
}

// Create fabrique une clé neuve. Elle n'écrase jamais une clé existante.
func Create(dir string) (*Vault, error) {
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}
	text := hex.EncodeToString(key)
	if err := WriteKey(dir, text, false); err != nil {
		return nil, err
	}
	return Parse(text)
}

// WriteKey écrit le fichier de clé (droits 600).
func WriteKey(dir, text string, replace bool) error {
	flags := os.O_WRONLY | os.O_CREATE | os.O_EXCL
	if replace {
		flags = os.O_WRONLY | os.O_CREATE | os.O_TRUNC
	}
	f, err := os.OpenFile(filepath.Join(dir, KeyFile), flags, 0o600)
	if err != nil {
		return fmt.Errorf("écriture de la clé : %w", err)
	}
	if _, err := f.WriteString(strings.TrimSpace(text) + "\n"); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// Text renvoie la clé pour son téléchargement par l'administrateur.
func (v *Vault) Text() string { return hex.EncodeToString(v.key) }

// Seal chiffre une valeur. « label » lie le texte chiffré à son emplacement :
// un secret copié dans une autre colonne ne se déchiffre pas.
func (v *Vault) Seal(label, plain string) string {
	if plain == "" {
		return ""
	}
	return base64.StdEncoding.EncodeToString(v.SealBytes(label, []byte(plain)))
}

// SealBytes est Seal pour des octets.
func (v *Vault) SealBytes(label string, plain []byte) []byte {
	nonce := make([]byte, v.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		panic(err) // Le système n'a plus de source d'aléa : rien n'est sûr.
	}
	return v.aead.Seal(nonce, nonce, plain, []byte(label))
}

// Open déchiffre une valeur de Seal.
func (v *Vault) Open(label, sealed string) (string, error) {
	if sealed == "" {
		return "", nil
	}
	raw, err := base64.StdEncoding.DecodeString(sealed)
	if err != nil {
		return "", errors.New("secret illisible")
	}
	plain, err := v.OpenBytes(label, raw)
	return string(plain), err
}

// OpenBytes déchiffre des octets de SealBytes.
func (v *Vault) OpenBytes(label string, sealed []byte) ([]byte, error) {
	n := v.aead.NonceSize()
	if len(sealed) < n {
		return nil, errors.New("secret illisible")
	}
	plain, err := v.aead.Open(nil, sealed[:n], sealed[n:], []byte(label))
	if err != nil {
		return nil, errors.New("secret illisible : la clé ne correspond pas à la base")
	}
	return plain, nil
}

// MAC calcule une empreinte avec un secret interne dérivé de la clé.
func (v *Vault) MAC(purpose string, data []byte) string {
	sub := hmac.New(sha256.New, v.key)
	sub.Write([]byte("supplyharbor|" + purpose))
	m := hmac.New(sha256.New, sub.Sum(nil))
	m.Write(data)
	return hex.EncodeToString(m.Sum(nil))
}

// Token fabrique un secret aléatoire lisible dans une adresse.
func Token(bytes int) string {
	b := make([]byte, bytes)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

// Hash est l'empreinte d'un secret aléatoire (session, code).
func Hash(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

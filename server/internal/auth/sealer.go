package auth

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"errors"
)

type Sealer struct {
	key []byte
}

var ErrUnsealable = errors.New("the stored value can't be decrypted with this server's UNBOTTLE_SECRET")

func (s *Service) Sealer(purpose string) *Sealer {
	k := sha256.Sum256([]byte("unbottle-" + purpose + ":" + s.secret))
	return &Sealer{key: k[:]}
}

func (s *Sealer) aead() (cipher.AEAD, error) {
	block, err := aes.NewCipher(s.key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

func (s *Sealer) Seal(plain, context []byte) ([]byte, error) {
	g, err := s.aead()
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, g.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	return g.Seal(nonce, nonce, plain, context), nil
}

func (s *Sealer) Open(sealed, context []byte) ([]byte, error) {
	g, err := s.aead()
	if err != nil {
		return nil, err
	}
	if len(sealed) < g.NonceSize()+g.Overhead() {
		return nil, ErrUnsealable
	}
	out, err := g.Open(nil, sealed[:g.NonceSize()], sealed[g.NonceSize():], context)
	if err != nil {
		return nil, ErrUnsealable
	}
	return out, nil
}

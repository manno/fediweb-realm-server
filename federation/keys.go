package federation

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"os"
	"path/filepath"
	"sync"
)

// LoadOrCreateKey keeps the realm's actor key at <dataDir>/<id>.key.pem so its identity
// survives restarts. An empty dataDir gives an ephemeral key.
func LoadOrCreateKey(dataDir, id string) (*rsa.PrivateKey, error) {
	if dataDir == "" {
		return rsa.GenerateKey(rand.Reader, 2048)
	}
	file := filepath.Join(dataDir, id+".key.pem")
	if b, err := os.ReadFile(file); err == nil {
		block, _ := pem.Decode(b)
		if block == nil {
			return nil, errors.New("bad key file " + file)
		}
		k, err := x509.ParsePKCS8PrivateKey(block.Bytes)
		if err != nil {
			return nil, err
		}
		rk, ok := k.(*rsa.PrivateKey)
		if !ok {
			return nil, errors.New("key is not RSA")
		}
		return rk, nil
	}
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return nil, err
	}
	der, _ := x509.MarshalPKCS8PrivateKey(key)
	return key, os.WriteFile(file, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), 0o600)
}

func publicKeyPEM(k *rsa.PrivateKey) string {
	der, _ := x509.MarshalPKIXPublicKey(&k.PublicKey)
	return string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))
}

// fileState is a tiny JSON-on-disk persistence for followers and used token ids.
type fileState struct {
	mu        sync.Mutex
	path      string
	Followers []Follower       `json:"followers"`
	UsedJTI   map[string]int64 `json:"usedJti"`
}

type Follower struct {
	ID    string `json:"id"`
	Inbox string `json:"inbox"`
}

func loadState(dataDir, id string) *fileState {
	s := &fileState{UsedJTI: map[string]int64{}}
	if dataDir != "" {
		s.path = filepath.Join(dataDir, id+"-federation.json")
		if b, err := os.ReadFile(s.path); err == nil {
			_ = json.Unmarshal(b, s)
		}
		if s.UsedJTI == nil {
			s.UsedJTI = map[string]int64{}
		}
	}
	return s
}

// save must be called with mu held.
func (s *fileState) save() {
	if s.path == "" {
		return
	}
	b, _ := json.MarshalIndent(s, "", " ")
	tmp := s.path + ".tmp"
	if os.WriteFile(tmp, b, 0o600) == nil {
		_ = os.Rename(tmp, s.path)
	}
}

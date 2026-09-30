// Package ctrl defines the BeamWG control protocol: small encrypted UDP
// messages exchanged on the same socket as AmneziaWG traffic. They carry
// join requests to the hub and the probes used for NAT hole punching.
//
// Wire format:
//
//	magic (4 bytes, little endian) | nonce (24 bytes) | XChaCha20-Poly1305(JSON)
//
// The magic is derived from the network secret, so on the wire control
// packets look like just another AmneziaWG message type.
package ctrl

import (
	"crypto/cipher"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"time"

	"golang.org/x/crypto/chacha20poly1305"

	"github.com/jughodorf/beamwg-vpn/internal/netconf"
)

// Message types.
const (
	TypeJoin   = "join"   // member -> hub: request to join / rejoin
	TypeJoined = "joined" // hub -> member: accepted, network parameters
	TypeWait   = "wait"   // hub -> member: waiting for the owner's approval
	TypeDeny   = "deny"   // hub -> member: rejected
	TypePing   = "ping"   // peer -> peer: path probe
	TypePong   = "pong"   // peer -> peer: probe reply
)

// MaxClockSkew bounds the accepted message timestamps (replay protection).
const MaxClockSkew = 3 * time.Minute

// JoinInfo describes the network to a newly accepted member.
type JoinInfo struct {
	ID        string              `json:"id"`
	Name      string              `json:"name"`
	Prefix    string              `json:"prefix"`
	IP        string              `json:"ip"`
	HubIP     string              `json:"hub_ip"`
	HubKey    string              `json:"hub_key"`
	MTU       int                 `json:"mtu"`
	Obf       netconf.Obfuscation `json:"obf"`
	HubCands  []string            `json:"hub_cands,omitempty"`
	Signal    string              `json:"sig,omitempty"`
	HubName   string              `json:"hub_name,omitempty"`
	HubHost   string              `json:"hub_host,omitempty"`
	Broadcast bool                `json:"bcast,omitempty"`
}

// Msg is a control message.
type Msg struct {
	Type string `json:"t"`
	// From is the sender's AmneziaWG public key (base64).
	From string `json:"f,omitempty"`
	// TS is the sender's clock in unix milliseconds.
	TS int64 `json:"ts"`
	// TX correlates pings with pongs.
	TX uint64 `json:"tx,omitempty"`
	// Name, OS and Ver describe a joining node.
	Name string `json:"n,omitempty"`
	OS   string `json:"os,omitempty"`
	Ver  string `json:"v,omitempty"`
	// Cands are the sender's candidate endpoints (ip:port).
	Cands []string `json:"c,omitempty"`
	// Obs is the source address the receiver of a ping saw.
	Obs string `json:"o,omitempty"`
	// Net is set in "joined" replies.
	Net *JoinInfo `json:"net,omitempty"`
	// Reason explains a "deny".
	Reason string `json:"r,omitempty"`
	// Boot identifies the sender's process run: when it changes the peer
	// restarted and WireGuard session keys cached for it are stale.
	Boot uint32 `json:"b,omitempty"`
}

const (
	magicLen = 4
	overhead = magicLen + chacha20poly1305.NonceSizeX + chacha20poly1305.Overhead
)

// Box seals and opens control packets for one network.
type Box struct {
	aead  cipher.AEAD
	magic uint32
}

// NewBox creates a Box from the derived control key and magic.
func NewBox(key [32]byte, magic uint32) *Box {
	aead, err := chacha20poly1305.NewX(key[:])
	if err != nil {
		panic(err)
	}
	return &Box{aead: aead, magic: magic}
}

// Magic returns the packet marker of this network.
func (b *Box) Magic() uint32 { return b.magic }

// Match reports whether pkt carries this network's control marker.
func (b *Box) Match(pkt []byte) bool {
	return len(pkt) >= overhead && binary.LittleEndian.Uint32(pkt) == b.magic
}

// Seal encodes and encrypts m, stamping the current time.
func (b *Box) Seal(m *Msg) ([]byte, error) {
	if m.TS == 0 {
		m.TS = time.Now().UnixMilli()
	}
	plain, err := json.Marshal(m)
	if err != nil {
		return nil, err
	}
	out := make([]byte, magicLen+chacha20poly1305.NonceSizeX, overhead+len(plain))
	binary.LittleEndian.PutUint32(out, b.magic)
	nonce := out[magicLen:]
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	return b.aead.Seal(out, nonce, plain, out[:magicLen]), nil
}

// Errors returned by Open.
var (
	ErrNotControl = errors.New("ctrl: not a control packet")
	ErrStale      = errors.New("ctrl: message timestamp outside of the accepted window")
)

// Open decrypts and decodes a control packet.
func (b *Box) Open(pkt []byte) (*Msg, error) {
	if !b.Match(pkt) {
		return nil, ErrNotControl
	}
	nonce := pkt[magicLen : magicLen+chacha20poly1305.NonceSizeX]
	plain, err := b.aead.Open(nil, nonce, pkt[magicLen+chacha20poly1305.NonceSizeX:], pkt[:magicLen])
	if err != nil {
		return nil, ErrNotControl
	}
	var m Msg
	if err := json.Unmarshal(plain, &m); err != nil {
		return nil, err
	}
	if d := time.Since(time.UnixMilli(m.TS)); d > MaxClockSkew || d < -MaxClockSkew {
		return nil, ErrStale
	}
	return &m, nil
}

// Seal encrypts arbitrary data with a 32-byte key (nonce prepended).
// It is used for the payloads placed on the rendezvous service.
func Seal(key [32]byte, plain []byte) []byte {
	aead, err := chacha20poly1305.NewX(key[:])
	if err != nil {
		panic(err)
	}
	out := make([]byte, chacha20poly1305.NonceSizeX, chacha20poly1305.NonceSizeX+len(plain)+aead.Overhead())
	if _, err := rand.Read(out); err != nil {
		panic(err)
	}
	return aead.Seal(out, out, plain, nil)
}

// Open decrypts data produced by Seal.
func Open(key [32]byte, sealed []byte) ([]byte, error) {
	aead, err := chacha20poly1305.NewX(key[:])
	if err != nil {
		return nil, err
	}
	if len(sealed) < chacha20poly1305.NonceSizeX+aead.Overhead() {
		return nil, errors.New("ctrl: sealed data too short")
	}
	return aead.Open(nil, sealed[:chacha20poly1305.NonceSizeX], sealed[chacha20poly1305.NonceSizeX:], nil)
}

// NewTX returns a random transaction id.
func NewTX() uint64 {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	return binary.LittleEndian.Uint64(b[:]) | 1
}

package protocol

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
)

const (
	ProbePacketSize = 32
	ProbeHeaderSize = 16
	ProbeTagSize    = 16
	ProbePayloadLen = 16
)

// ProbeTag computes HMAC-SHA256(key, header[:16])[:16].
func ProbeTag(key, header16 []byte) [ProbeTagSize]byte {
	mac := hmac.New(sha256.New, key)
	mac.Write(header16)
	var tag [ProbeTagSize]byte
	copy(tag[:], mac.Sum(nil)[:ProbeTagSize])
	return tag
}

// BuildProbePacket builds a 32-byte PING/PONG packet for the given ssrc/seq.
func BuildProbePacket(typ byte, key []byte, ssrc, seq uint32) ([]byte, error) {
	if typ != UDPTypeProbePing && typ != UDPTypeProbePong {
		return nil, fmt.Errorf("invalid probe type %d", typ)
	}
	if len(key) != 16 {
		return nil, fmt.Errorf("probe key must be 16 bytes, got %d", len(key))
	}
	if seq < 1 {
		return nil, fmt.Errorf("probe_seq must be >= 1")
	}
	pkt := make([]byte, ProbePacketSize)
	pkt[0] = typ
	pkt[1] = 0
	binary.BigEndian.PutUint16(pkt[2:4], ProbePayloadLen)
	binary.BigEndian.PutUint32(pkt[4:8], ssrc)
	binary.BigEndian.PutUint32(pkt[8:12], 0)
	binary.BigEndian.PutUint32(pkt[12:16], seq)
	tag := ProbeTag(key, pkt[:ProbeHeaderSize])
	copy(pkt[ProbeHeaderSize:], tag[:])
	return pkt, nil
}

// ParsedProbe is a verified probe packet.
type ParsedProbe struct {
	Type byte
	SSRC uint32
	Seq  uint32
}

// ParseProbePacket validates a 32-byte probe packet, including HMAC-SHA256 tag.
func ParseProbePacket(pkt, key []byte) (ParsedProbe, error) {
	var out ParsedProbe
	if len(pkt) != ProbePacketSize {
		return out, fmt.Errorf("probe packet length must be %d, got %d", ProbePacketSize, len(pkt))
	}
	typ := pkt[0]
	if typ != UDPTypeProbePing && typ != UDPTypeProbePong {
		return out, fmt.Errorf("invalid probe type 0x%02x", typ)
	}
	if pkt[1] != 0 {
		return out, errors.New("probe flags must be 0")
	}
	if binary.BigEndian.Uint16(pkt[2:4]) != ProbePayloadLen {
		return out, errors.New("probe payload_len must be 16")
	}
	if binary.BigEndian.Uint32(pkt[8:12]) != 0 {
		return out, errors.New("probe reserved must be 0")
	}
	seq := binary.BigEndian.Uint32(pkt[12:16])
	if seq < 1 {
		return out, errors.New("probe_seq must be >= 1")
	}
	want := ProbeTag(key, pkt[:ProbeHeaderSize])
	if !hmac.Equal(pkt[ProbeHeaderSize:], want[:]) {
		return out, errors.New("probe hmac mismatch")
	}
	out.Type = typ
	out.SSRC = binary.BigEndian.Uint32(pkt[4:8])
	out.Seq = seq
	return out, nil
}

// NonceHex builds the hello nonce: hex(header{type=1, connectionId, 0, 0}).
// Mirrors gateway generateUdpHeader(0,0,0) (app.js:480-487,504-505).
func NonceHex(connectionID uint32) string {
	h := UDPHeader{Type: UDPTypeAudio, ConnectionID: connectionID}
	return hex.EncodeToString(h.Marshal())
}

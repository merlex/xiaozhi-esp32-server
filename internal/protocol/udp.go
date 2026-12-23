package protocol

import (
	"encoding/binary"
	"fmt"
)

const (
	UDPHeaderSize    = 16
	UDPMaxDatagram   = 2048
	UDPMaxPayloadLen = 1200

	UDPTypeAudio     = 0x01
	UDPTypeProbePing = 0x02
	UDPTypeProbePong = 0x03
)

// UDPHeader is the 16-byte big-endian header of every UDP datagram.
type UDPHeader struct {
	Type         uint8
	Flags        uint8
	PayloadLen   uint16
	ConnectionID uint32
	Timestamp    uint32
	Sequence     uint32
}

// Marshal encodes the header into a fresh 16-byte slice.
func (h UDPHeader) Marshal() []byte {
	var b [UDPHeaderSize]byte
	h.marshalInto(b[:])
	return b[:]
}

func (h UDPHeader) marshalInto(b []byte) {
	b[0] = h.Type
	b[1] = h.Flags
	binary.BigEndian.PutUint16(b[2:4], h.PayloadLen)
	binary.BigEndian.PutUint32(b[4:8], h.ConnectionID)
	binary.BigEndian.PutUint32(b[8:12], h.Timestamp)
	binary.BigEndian.PutUint32(b[12:16], h.Sequence)
}

// ParseUDPHeader parses the first 16 bytes of a datagram.
func ParseUDPHeader(b []byte) (UDPHeader, error) {
	if len(b) < UDPHeaderSize {
		return UDPHeader{}, fmt.Errorf("datagram too short: %d", len(b))
	}
	return UDPHeader{
		Type:         b[0],
		Flags:        b[1],
		PayloadLen:   binary.BigEndian.Uint16(b[2:4]),
		ConnectionID: binary.BigEndian.Uint32(b[4:8]),
		Timestamp:    binary.BigEndian.Uint32(b[8:12]),
		Sequence:     binary.BigEndian.Uint32(b[12:16]),
	}, nil
}

// IsNewerSequence reports whether seq is newer than last in wrap-safe uint32 arithmetic.
func IsNewerSequence(seq, last uint32) bool {
	return int32(seq-last) > 0
}

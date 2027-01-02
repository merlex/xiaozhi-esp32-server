package protocol

import (
	"encoding/binary"
	"fmt"
)

const (
	WSBinaryHeaderV2Size = 16
	WSBinaryHeaderV3Size = 4
	WSBinaryVersionV2    = 2

	WSBinaryTypeOpus = 0
	WSBinaryTypeJSON = 1
)

// WSBinaryFrame is a decoded WebSocket binary protocol v2/v3 frame.
type WSBinaryFrame struct {
	Version   uint16
	Type      uint16
	Timestamp uint32
	Payload   []byte
}

// EncodeWSBinaryV2 encodes a BinaryProtocol2 frame (16-byte big-endian header).
func EncodeWSBinaryV2(msgType uint16, timestamp uint32, payload []byte) ([]byte, error) {
	if uint64(len(payload)) > uint64(^uint32(0)) {
		return nil, fmt.Errorf("ws binary v2 payload too large: %d", len(payload))
	}
	out := make([]byte, WSBinaryHeaderV2Size+len(payload))
	binary.BigEndian.PutUint16(out[0:2], WSBinaryVersionV2)
	binary.BigEndian.PutUint16(out[2:4], msgType)
	binary.BigEndian.PutUint32(out[4:8], 0)
	binary.BigEndian.PutUint32(out[8:12], timestamp)
	binary.BigEndian.PutUint32(out[12:16], uint32(len(payload)))
	copy(out[WSBinaryHeaderV2Size:], payload)
	return out, nil
}

// DecodeWSBinaryV2 decodes and validates a BinaryProtocol2 frame.
func DecodeWSBinaryV2(frame []byte) (WSBinaryFrame, error) {
	var f WSBinaryFrame
	if len(frame) < WSBinaryHeaderV2Size {
		return f, fmt.Errorf("ws binary v2 frame too short: %d", len(frame))
	}
	version := binary.BigEndian.Uint16(frame[0:2])
	if version != WSBinaryVersionV2 {
		return f, fmt.Errorf("ws binary v2 bad version: %d", version)
	}
	payloadSize := binary.BigEndian.Uint32(frame[12:16])
	if uint64(WSBinaryHeaderV2Size)+uint64(payloadSize) != uint64(len(frame)) {
		return f, fmt.Errorf("ws binary v2 payload size mismatch: header=%d frame=%d", payloadSize, len(frame))
	}
	f.Version = version
	f.Type = binary.BigEndian.Uint16(frame[2:4])
	f.Timestamp = binary.BigEndian.Uint32(frame[8:12])
	f.Payload = frame[WSBinaryHeaderV2Size:]
	return f, nil
}

// EncodeWSBinaryV3 encodes a BinaryProtocol3 frame (4-byte big-endian header).
func EncodeWSBinaryV3(msgType uint8, payload []byte) ([]byte, error) {
	if len(payload) > 0xFFFF {
		return nil, fmt.Errorf("ws binary v3 payload too large: %d", len(payload))
	}
	out := make([]byte, WSBinaryHeaderV3Size+len(payload))
	out[0] = msgType
	out[1] = 0
	binary.BigEndian.PutUint16(out[2:4], uint16(len(payload)))
	copy(out[WSBinaryHeaderV3Size:], payload)
	return out, nil
}

// DecodeWSBinaryV3 decodes and validates a BinaryProtocol3 frame.
func DecodeWSBinaryV3(frame []byte) (WSBinaryFrame, error) {
	var f WSBinaryFrame
	if len(frame) < WSBinaryHeaderV3Size {
		return f, fmt.Errorf("ws binary v3 frame too short: %d", len(frame))
	}
	if frame[1] != 0 {
		return f, fmt.Errorf("ws binary v3 reserved byte must be 0: %d", frame[1])
	}
	payloadSize := int(binary.BigEndian.Uint16(frame[2:4]))
	if WSBinaryHeaderV3Size+payloadSize != len(frame) {
		return f, fmt.Errorf("ws binary v3 payload size mismatch: header=%d frame=%d", payloadSize, len(frame))
	}
	f.Version = 3
	f.Type = uint16(frame[0])
	f.Payload = frame[WSBinaryHeaderV3Size:]
	return f, nil
}

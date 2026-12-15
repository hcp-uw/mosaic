// Package turn is Mosaic's UDP relay. It sits between direct hole punching and
// the TCP relay: peers that can't punch through (symmetric NAT on both sides)
// but still have UDP send through it.
//
// Every peer keeps one allocation on the server, keyed by its P2P ID. Getting an
// allocation takes a cookie round trip so a spoofed source address can't claim
// someone's ID, and the server hands back a secret token. Every SEND carries the
// token, so the server knows who the sender is without trusting a sender field,
// and a NAT rebinding just moves the allocation to the new address.
//
// Frames are [magic 'M' 'T'][op][body], one per datagram:
//
//	ALLOCATE   c→s  [idLen u8][id][cookie 0 or 16 bytes]
//	CHALLENGE  s→c  [cookie 16]
//	ALLOCATED  s→c  [token 16]
//	REFRESH    c→s  [token 16]
//	REFRESHED  s→c  (empty)
//	SEND       c→s  [token 16][targetLen u8][target][payload]
//	DATA       s→c  [senderLen u8][sender][payload]
//	ERROR      s→c  [code u8][idLen u8][id]
package turn

import (
	"errors"
)

const (
	magic0 byte = 'M'
	magic1 byte = 'T'

	OpAllocate  byte = 0x01
	OpChallenge byte = 0x02
	OpAllocated byte = 0x03
	OpRefresh   byte = 0x04
	OpRefreshed byte = 0x05
	OpSend      byte = 0x06
	OpData      byte = 0x07
	OpError     byte = 0x08
)

// Error codes carried in an ERROR frame
const (
	// ErrorTargetUnknown means the target has no allocation, so it can't be reached through this relay
	ErrorTargetUnknown byte = 0x01
	// ErrorIDTaken means another live address already holds this peer ID
	ErrorIDTaken byte = 0x02
	// ErrorNoAllocation means the token is unknown, usually after a server restart, so allocate again
	ErrorNoAllocation byte = 0x03
	// ErrorAllocationLimit means this IP already holds the maximum number of allocations
	ErrorAllocationLimit byte = 0x04
)

const (
	tokenSize   = 16
	cookieSize  = 16
	headerSize  = 3
	maxIDLength = 255

	// MaxDatagram is the largest UDP payload the relay reads or writes
	MaxDatagram = 65507
)

var errMalformed = errors.New("turn: malformed frame")

func frame(op byte, bodyLength int) []byte {
	buffer := make([]byte, headerSize, headerSize+bodyLength)
	buffer[0], buffer[1], buffer[2] = magic0, magic1, op
	return buffer
}

// parseFrame splits a datagram into its op and body
func parseFrame(datagram []byte) (byte, []byte, error) {
	if len(datagram) < headerSize || datagram[0] != magic0 || datagram[1] != magic1 {
		return 0, nil, errMalformed
	}
	return datagram[2], datagram[headerSize:], nil
}

// readID reads a length-prefixed peer ID and returns it with the remaining bytes
func readID(body []byte) (string, []byte, error) {
	if len(body) < 1 {
		return "", nil, errMalformed
	}
	length := int(body[0])
	if length == 0 || len(body) < 1+length {
		return "", nil, errMalformed
	}
	return string(body[1 : 1+length]), body[1+length:], nil
}

func appendID(buffer []byte, id string) []byte {
	buffer = append(buffer, byte(len(id)))
	return append(buffer, id...)
}

func encodeAllocate(peerID string, cookie []byte) []byte {
	buffer := frame(OpAllocate, 1+len(peerID)+len(cookie))
	buffer = appendID(buffer, peerID)
	return append(buffer, cookie...)
}

func encodeChallenge(cookie []byte) []byte {
	return append(frame(OpChallenge, cookieSize), cookie...)
}

func encodeAllocated(token [tokenSize]byte) []byte {
	return append(frame(OpAllocated, tokenSize), token[:]...)
}

func encodeRefresh(token [tokenSize]byte) []byte {
	return append(frame(OpRefresh, tokenSize), token[:]...)
}

func encodeRefreshed() []byte {
	return frame(OpRefreshed, 0)
}

func encodeSend(token [tokenSize]byte, targetID string, payload []byte) []byte {
	buffer := frame(OpSend, tokenSize+1+len(targetID)+len(payload))
	buffer = append(buffer, token[:]...)
	buffer = appendID(buffer, targetID)
	return append(buffer, payload...)
}

func encodeData(senderID string, payload []byte) []byte {
	buffer := frame(OpData, 1+len(senderID)+len(payload))
	buffer = appendID(buffer, senderID)
	return append(buffer, payload...)
}

func encodeError(code byte, peerID string) []byte {
	buffer := frame(OpError, 2+len(peerID))
	buffer = append(buffer, code)
	return appendID(buffer, peerID)
}

func readToken(body []byte) ([tokenSize]byte, []byte, error) {
	var token [tokenSize]byte
	if len(body) < tokenSize {
		return token, nil, errMalformed
	}
	copy(token[:], body[:tokenSize])
	return token, body[tokenSize:], nil
}

// sendOverhead is how many bytes a SEND adds on top of the payload
func sendOverhead(targetID string) int {
	return headerSize + tokenSize + 1 + len(targetID)
}

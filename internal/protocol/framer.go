// Package protocol turns a copy of Postgres wire traffic into statement and
// transaction events. It only observes: nothing here touches the connection.
package protocol

import "encoding/binary"

const (
	headerSize = 5       // type byte + 4-byte length
	maxLength  = 1 << 30 // Postgres never sends a message over 1 GB
)

// Message is one complete wire message. Body excludes the type and length.
type Message struct {
	Type      byte
	Body      []byte
	Truncated bool // the real body was longer than the framer's cap
}

// Framer splits a byte stream into messages. It runs inside the forwarding
// goroutine, so it only looks at headers and copies bodies; it never parses.
type Framer struct {
	maxBody int
	skip    func(typ byte) bool
	emit    func(Message)

	header    [headerSize]byte
	headerLen int
	skipping  bool
	remaining int // body bytes still to come for the current message
	body      []byte
	truncated bool
	broken    bool
}

// NewFramer keeps at most maxBody bytes of each body. Message types for which
// skip returns true are stepped over without being copied. skip is called once
// per message, in order, and may be nil.
func NewFramer(maxBody int, skip func(typ byte) bool, emit func(Message)) *Framer {
	return &Framer{maxBody: maxBody, skip: skip, emit: emit}
}

// Broken reports that the stream was not valid Postgres traffic. The framer
// ignores all further input, because message boundaries are lost for good.
func (f *Framer) Broken() bool { return f.broken }

// Write consumes the next piece of the stream. p is not retained.
func (f *Framer) Write(p []byte) {
	for len(p) > 0 && !f.broken {
		if f.headerLen < headerSize {
			n := copy(f.header[f.headerLen:], p)
			f.headerLen += n
			p = p[n:]
			if f.headerLen == headerSize {
				f.startBody()
			}
			continue
		}
		p = f.readBody(p)
	}
}

func (f *Framer) startBody() {
	length := binary.BigEndian.Uint32(f.header[1:])
	if length < 4 || length > maxLength {
		f.broken = true
		return
	}
	f.remaining = int(length) - 4
	f.truncated = f.remaining > f.maxBody
	f.skipping = f.skip != nil && f.skip(f.header[0])
	if !f.skipping {
		f.body = make([]byte, 0, min(f.remaining, f.maxBody))
	}
	if f.remaining == 0 {
		f.finish()
	}
}

func (f *Framer) readBody(p []byte) []byte {
	n := min(f.remaining, len(p))
	if !f.skipping {
		keep := min(n, f.maxBody-len(f.body))
		f.body = append(f.body, p[:keep]...)
	}
	f.remaining -= n
	if f.remaining == 0 {
		f.finish()
	}
	return p[n:]
}

func (f *Framer) finish() {
	if !f.skipping {
		f.emit(Message{Type: f.header[0], Body: f.body, Truncated: f.truncated})
	}
	f.headerLen, f.body = 0, nil
}

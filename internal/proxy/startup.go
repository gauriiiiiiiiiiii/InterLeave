package proxy

import (
	"encoding/binary"
	"fmt"
	"io"
	"net"

	"github.com/jackc/pgx/v5/pgproto3"
)

// Special codes that clients send in place of a protocol version.
const (
	cancelRequestCode = 80877102
	sslRequestCode    = 80877103
	gssEncRequestCode = 80877104
)

const maxStartupSize = 10000 // the limit Postgres itself uses

// readStartup returns the first packet that must reach Postgres, exactly as
// the client sent it, and whether it is a CancelRequest. Requests for
// encryption are refused on the way, because encrypted traffic can't be read.
func readStartup(client net.Conn) (packet []byte, isCancel bool, err error) {
	for {
		packet, err = readStartupPacket(client)
		if err != nil {
			return nil, false, err
		}
		switch binary.BigEndian.Uint32(packet[4:]) {
		case sslRequestCode, gssEncRequestCode:
			if _, err := client.Write([]byte{'N'}); err != nil {
				return nil, false, err
			}
		case cancelRequestCode:
			return packet, true, nil
		default:
			return packet, false, nil
		}
	}
}

// readStartupPacket reads a packet without a type byte: length, code, body.
func readStartupPacket(client net.Conn) ([]byte, error) {
	header := make([]byte, 4)
	if _, err := io.ReadFull(client, header); err != nil {
		return nil, err
	}
	size := binary.BigEndian.Uint32(header)
	if size < 8 || size > maxStartupSize {
		return nil, fmt.Errorf("invalid startup packet length %d", size)
	}
	packet := make([]byte, size)
	copy(packet, header)
	_, err := io.ReadFull(client, packet[4:])
	return packet, err
}

// sendUnreachable tells the client why it can't connect, in a form that every
// Postgres driver displays.
func sendUnreachable(client net.Conn, cause error) {
	msg, err := (&pgproto3.ErrorResponse{
		Severity: "FATAL",
		Code:     "08006", // connection_failure
		Message:  "interleave: cannot reach Postgres: " + cause.Error(),
	}).Encode(nil)
	if err == nil {
		client.Write(msg)
	}
}

package labtest

import (
	"encoding/binary"
	"net"
	"testing"
	"time"
)

// NTPPort is the port of StartNTP's server on the host. The nodes reach it at NTPAddress, the
// host's address on their user-mode network, and their TimeSync must set this port. A test does not
// have the privileges for NTP's own port.
const NTPPort = 12300

// NTPAddress is the host's address on the VMs' user-mode network, where StartNTP's server answers.
// A node's status shows it as the server it follows.
//
// A node must not route this address elsewhere. chalkctl's connections through a forwarded port
// also come from it, so the node would send its answers over the wrong link. To reach a listener of
// the test through another node, forward another guest address to it with chalklab create
// --guest-forward GUEST=HOST, such as 10.0.2.100:8080=127.0.0.1:<port>, and route that address.
const NTPAddress = "10.0.2.2"

// StartNTP answers NTP requests on NTPPort of the host's loopback interface until the test ends. It
// is a stratum 1 server with the host's clock. In a node's TimeSync, use it as
//
//	servers: [{host: 10.0.2.2, nts: false, port: 12300}]
func StartNTP(t *testing.T) {
	t.Helper()
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: NTPPort})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	go func() {
		buf := make([]byte, 1024)
		for {
			n, addr, err := conn.ReadFromUDP(buf)
			if err != nil {
				return
			}
			if n < 48 {
				continue
			}
			received := time.Now()
			conn.WriteToUDP(ntpResponse(buf[:48], received, time.Now()), addr)
		}
	}()
}

// ntpResponse returns the answer to a client's request (RFC 5905). The request's transmit time
// becomes the origin time, so that the client can match the answer to its request.
func ntpResponse(request []byte, received, transmitted time.Time) []byte {
	r := make([]byte, 48)
	version := request[0] >> 3 & 7
	r[0] = version<<3 | 4                    // no leap second pending, server mode
	r[1] = 1                                 // stratum 1, a reference clock
	r[2] = request[2]                        // the client's poll interval
	r[3] = 0xec                              // precision of 2^-20 seconds
	binary.BigEndian.PutUint32(r[8:], 1<<10) // root dispersion of 1/64 seconds
	copy(r[12:], "GPS\x00")
	putNTPTime(r[16:], received)
	copy(r[24:32], request[40:48])
	putNTPTime(r[32:], received)
	putNTPTime(r[40:], transmitted)
	return r
}

// putNTPTime writes t as a 64-bit NTP timestamp: seconds since 1900 and a binary fraction.
func putNTPTime(b []byte, t time.Time) {
	const unixToNTP = 2208988800
	binary.BigEndian.PutUint32(b, uint32(t.Unix()+unixToNTP))
	binary.BigEndian.PutUint32(b[4:], uint32(uint64(t.Nanosecond())<<32/1e9))
}

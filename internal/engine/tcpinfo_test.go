package engine

import (
	"io"
	"net"
	"runtime"
	"testing"
)

// Reads real tcp_info from a real socket and checks the offsets against
// numbers we know: the bytes we received, and the segments they came in.
func TestTCPInfoOffsets(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("tcp_info is read on Linux only")
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	const n = 3 << 20
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		c.Write(make([]byte, n))
		c.Close()
	}()
	c, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := io.ReadFull(c, make([]byte, n)); err != nil {
		t.Fatal(err)
	}
	st, ok := connTCPInfo(c)
	if !ok {
		t.Fatal("couldn't read tcp_info")
	}
	t.Logf("%+v", st)
	// TCP counts the server's FIN as one byte of sequence space, if it has arrived yet.
	if st.BytesIn != n && st.BytesIn != n+1 {
		t.Fatalf("bytes_received = %d, want %d: the offsets are wrong for this kernel", st.BytesIn, n)
	}
	if st.DataSegsIn == 0 || uint64(st.DataSegsIn) > n {
		t.Fatalf("data_segs_in = %d: implausible", st.DataSegsIn)
	}
	if st.RTTus == 0 || st.RTTus > 1e6 {
		t.Fatalf("rtt = %d µs on loopback: implausible", st.RTTus)
	}
}

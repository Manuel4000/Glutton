package torrent

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"crypto/rc4"
	"crypto/sha1"
	"encoding/binary"
	"errors"
	"io"
	"math/big"
	"net"
	"time"
)

// Message Stream Encryption (the "encryption" option in BitTorrent clients).
// Diffie-Hellman over a 768-bit prime, then RC4 with the first 1 KiB discarded.

var mseP, _ = new(big.Int).SetString("FFFFFFFFFFFFFFFFC90FDAA22168C234C4C6628B80DC1CD129024E088A67CC74020BBEA63B139B22514A08798E3404DDEF9519B3CD3A431B302B0A6DF25F14374FE1356D6D51C245E485B576625E7EC6F44C42E9A63A36210000000000090563", 16)
var mseG = big.NewInt(2)

func mseKeyPair() (*big.Int, []byte) {
	b := make([]byte, 20)
	rand.Read(b)
	x := new(big.Int).SetBytes(b)
	y := new(big.Int).Exp(mseG, x, mseP).Bytes()
	out := make([]byte, 96)
	copy(out[96-len(y):], y)
	return x, out
}

func mseSecret(x *big.Int, peerY []byte) []byte {
	s := new(big.Int).Exp(new(big.Int).SetBytes(peerY), x, mseP).Bytes()
	out := make([]byte, 96)
	copy(out[96-len(s):], s)
	return out
}

func sha(parts ...[]byte) []byte {
	h := sha1.New()
	for _, p := range parts {
		h.Write(p)
	}
	return h.Sum(nil)
}

func rc4Discard(key []byte) *rc4.Cipher {
	c, _ := rc4.NewCipher(key)
	d := make([]byte, 1024)
	c.XORKeyStream(d, d)
	return c
}

func randPad(maxLen int) []byte {
	var n [2]byte
	rand.Read(n[:])
	p := make([]byte, int(binary.BigEndian.Uint16(n[:]))%(maxLen+1))
	rand.Read(p)
	return p
}

// cryptoConn reads through a buffered reader and (optionally) RC4.
type cryptoConn struct {
	net.Conn
	r   io.Reader
	enc *rc4.Cipher
	dec *rc4.Cipher
}

func (c *cryptoConn) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	if c.dec != nil && n > 0 {
		c.dec.XORKeyStream(p[:n], p[:n])
	}
	return n, err
}

func (c *cryptoConn) Write(p []byte) (int, error) {
	if c.enc == nil {
		return c.Conn.Write(p)
	}
	buf := make([]byte, len(p))
	c.enc.XORKeyStream(buf, p)
	return c.Conn.Write(buf)
}

// prefixConn replays bytes that were read early (e.g. data after the handshake).
type prefixConn struct {
	net.Conn
	r io.Reader
}

func (c *prefixConn) Read(p []byte) (int, error) { return c.r.Read(p) }

var vc = make([]byte, 8)

// syncOn scans r for pattern within limit bytes.
func syncOn(r *bufio.Reader, pattern []byte, limit int) error {
	win := make([]byte, 0, limit+len(pattern))
	for len(win) < limit+len(pattern) {
		b, err := r.ReadByte()
		if err != nil {
			return err
		}
		win = append(win, b)
		if len(win) >= len(pattern) && bytes.Equal(win[len(win)-len(pattern):], pattern) {
			return nil
		}
	}
	return errors.New("encryption handshake: sync failed")
}

// mseInitiate runs the outgoing handshake; ia (our BT handshake) rides along.
func mseInitiate(conn net.Conn, ih [20]byte, ia []byte) (net.Conn, error) {
	conn.SetDeadline(time.Now().Add(15 * time.Second))
	defer conn.SetDeadline(time.Time{})
	xa, ya := mseKeyPair()
	if _, err := conn.Write(append(ya, randPad(128)...)); err != nil {
		return nil, err
	}
	br := bufio.NewReaderSize(conn, 32<<10)
	yb := make([]byte, 96)
	if _, err := io.ReadFull(br, yb); err != nil {
		return nil, err
	}
	s := mseSecret(xa, yb)
	enc := rc4Discard(sha([]byte("keyA"), s, ih[:]))
	dec := rc4Discard(sha([]byte("keyB"), s, ih[:]))
	req2, req3 := sha([]byte("req2"), ih[:]), sha([]byte("req3"), s)
	x := make([]byte, 20)
	for i := range x {
		x[i] = req2[i] ^ req3[i]
	}
	plain := make([]byte, 0, 16+len(ia))
	plain = append(plain, vc...)
	plain = binary.BigEndian.AppendUint32(plain, 0x03) // offer plaintext or RC4
	plain = binary.BigEndian.AppendUint16(plain, 0)    // no PadC
	plain = binary.BigEndian.AppendUint16(plain, uint16(len(ia)))
	plain = append(plain, ia...)
	encd := make([]byte, len(plain))
	enc.XORKeyStream(encd, plain)
	msg := append(sha([]byte("req1"), s), x...)
	if _, err := conn.Write(append(msg, encd...)); err != nil {
		return nil, err
	}
	want := make([]byte, 8)
	dec.XORKeyStream(want, vc)
	if err := syncOn(br, want, 512); err != nil {
		return nil, err
	}
	hdr := make([]byte, 6)
	if _, err := io.ReadFull(br, hdr); err != nil {
		return nil, err
	}
	dec.XORKeyStream(hdr, hdr)
	sel := binary.BigEndian.Uint32(hdr[:4])
	padD := int(binary.BigEndian.Uint16(hdr[4:]))
	if padD > 512 {
		return nil, errors.New("encryption handshake: bad padding")
	}
	pad := make([]byte, padD)
	if _, err := io.ReadFull(br, pad); err != nil {
		return nil, err
	}
	dec.XORKeyStream(pad, pad)
	switch sel {
	case 2:
		return &cryptoConn{Conn: conn, r: br, enc: enc, dec: dec}, nil
	case 1:
		return &cryptoConn{Conn: conn, r: br}, nil
	}
	return nil, errors.New("encryption handshake: peer chose no method")
}

// mseAccept runs the incoming handshake. find maps HASH('req2', SKEY) to an info hash.
func mseAccept(conn net.Conn, br *bufio.Reader, find func(req2 []byte) ([20]byte, bool), allowPlain bool) (net.Conn, [20]byte, []byte, error) {
	var ih [20]byte
	ya := make([]byte, 96)
	if _, err := io.ReadFull(br, ya); err != nil {
		return nil, ih, nil, err
	}
	xb, yb := mseKeyPair()
	if _, err := conn.Write(append(yb, randPad(128)...)); err != nil {
		return nil, ih, nil, err
	}
	s := mseSecret(xb, ya)
	if err := syncOn(br, sha([]byte("req1"), s), 512); err != nil {
		return nil, ih, nil, err
	}
	x := make([]byte, 20)
	if _, err := io.ReadFull(br, x); err != nil {
		return nil, ih, nil, err
	}
	req3 := sha([]byte("req3"), s)
	for i := range x {
		x[i] ^= req3[i]
	}
	ih, ok := find(x)
	if !ok {
		return nil, ih, nil, errors.New("encrypted peer asked for an unknown torrent")
	}
	dec := rc4Discard(sha([]byte("keyA"), s, ih[:]))
	enc := rc4Discard(sha([]byte("keyB"), s, ih[:]))
	hdr := make([]byte, 14)
	if _, err := io.ReadFull(br, hdr); err != nil {
		return nil, ih, nil, err
	}
	dec.XORKeyStream(hdr, hdr)
	if !bytes.Equal(hdr[:8], vc) {
		return nil, ih, nil, errors.New("encryption handshake: bad VC")
	}
	provide := binary.BigEndian.Uint32(hdr[8:12])
	padC := int(binary.BigEndian.Uint16(hdr[12:14]))
	if padC > 512 {
		return nil, ih, nil, errors.New("encryption handshake: bad padding")
	}
	rest := make([]byte, padC+2)
	if _, err := io.ReadFull(br, rest); err != nil {
		return nil, ih, nil, err
	}
	dec.XORKeyStream(rest, rest)
	iaLen := int(binary.BigEndian.Uint16(rest[padC:]))
	ia := make([]byte, iaLen)
	if _, err := io.ReadFull(br, ia); err != nil {
		return nil, ih, nil, err
	}
	dec.XORKeyStream(ia, ia)
	var sel uint32
	switch {
	case provide&2 != 0:
		sel = 2
	case provide&1 != 0 && allowPlain:
		sel = 1
	default:
		return nil, ih, nil, errors.New("encryption handshake: no common method")
	}
	reply := append(append([]byte{}, vc...), 0, 0, 0, byte(sel), 0, 0)
	out := make([]byte, len(reply))
	enc.XORKeyStream(out, reply)
	if _, err := conn.Write(out); err != nil {
		return nil, ih, nil, err
	}
	if sel == 2 {
		return &cryptoConn{Conn: conn, r: br, enc: enc, dec: dec}, ih, ia, nil
	}
	return &cryptoConn{Conn: conn, r: br}, ih, ia, nil
}

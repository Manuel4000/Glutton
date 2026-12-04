//go:build ignore

// winres writes cmd/glutton/rsrc_windows_<arch>.syso: the Windows build's icon, its version
// details (shown in Properties › Details and Task Manager) and its application manifest.
// Run from the repository root:  go run packaging/windows/winres/main.go -version 2.4.0
//
// A .syso is a COFF object holding a .rsrc section; the Go linker places it in the .exe.
package main

import (
	"bytes"
	"encoding/binary"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode/utf16"
)

type image struct {
	w, h, colors byte
	planes, bpp  uint16
	data         []byte
}

func readICO(path string) []image {
	b, err := os.ReadFile(path)
	if err != nil {
		panic(err)
	}
	n := int(binary.LittleEndian.Uint16(b[4:]))
	var out []image
	for i := 0; i < n; i++ {
		e := b[6+16*i:]
		size := binary.LittleEndian.Uint32(e[8:])
		off := binary.LittleEndian.Uint32(e[12:])
		out = append(out, image{w: e[0], h: e[1], colors: e[2], planes: binary.LittleEndian.Uint16(e[4:]),
			bpp: binary.LittleEndian.Uint16(e[6:]), data: b[off : off+size]})
	}
	return out
}

const (
	rtIcon      = 3
	rtGroupIcon = 14
	rtVersion   = 16
	rtManifest  = 24
	langEnUS    = 0x0409
)

func utf16z(s string) []byte {
	var b bytes.Buffer
	for _, r := range utf16.Encode([]rune(s)) {
		binary.Write(&b, binary.LittleEndian, r)
	}
	b.Write([]byte{0, 0})
	return b.Bytes()
}

func pad4(b *bytes.Buffer) {
	for b.Len()%4 != 0 {
		b.WriteByte(0)
	}
}

// node builds one VS_VERSIONINFO-style block: length, value length, type, key, value, children.
func node(key string, value []byte, valueLen uint16, text bool, children ...[]byte) []byte {
	var b bytes.Buffer
	b.Write([]byte{0, 0})
	binary.Write(&b, binary.LittleEndian, valueLen)
	typ := uint16(0)
	if text {
		typ = 1
	}
	binary.Write(&b, binary.LittleEndian, typ)
	b.Write(utf16z(key))
	pad4(&b)
	b.Write(value)
	for _, c := range children {
		pad4(&b)
		b.Write(c)
	}
	out := b.Bytes()
	binary.LittleEndian.PutUint16(out, uint16(len(out)))
	return out
}

func versionInfo(version string) []byte {
	var n [4]uint16
	for i, p := range strings.SplitN(strings.TrimPrefix(version, "v"), ".", 4) {
		v, _ := strconv.Atoi(strings.TrimFunc(p, func(r rune) bool { return r < '0' || r > '9' }))
		n[i] = uint16(v)
	}
	var fixed bytes.Buffer
	for _, v := range []uint32{0xFEEF04BD, 0x00010000,
		uint32(n[0])<<16 | uint32(n[1]), uint32(n[2])<<16 | uint32(n[3]), // file version
		uint32(n[0])<<16 | uint32(n[1]), uint32(n[2])<<16 | uint32(n[3]), // product version
		0x3F, 0, 0x00040004, 1, 0, 0, 0} { // flags mask, flags, Windows NT, application
		binary.Write(&fixed, binary.LittleEndian, v)
	}
	ver := fmt.Sprintf("%d.%d.%d.%d", n[0], n[1], n[2], n[3])
	str := func(k, v string) []byte { return node(k, utf16z(v), uint16(len(utf16.Encode([]rune(v)))+1), true) }
	table := node("040904B0", nil, 0, true,
		str("CompanyName", "Glutton"),
		str("FileDescription", "Glutton"),
		str("FileVersion", ver),
		str("InternalName", "glutton"),
		str("LegalCopyright", "MIT License, the Glutton authors"),
		str("OriginalFilename", "Glutton.exe"),
		str("ProductName", "Glutton download manager"),
		str("ProductVersion", strings.TrimPrefix(version, "v")),
		str("Comments", "Downloads links, YouTube videos and torrents as fast as your line allows"))
	var tr bytes.Buffer
	binary.Write(&tr, binary.LittleEndian, []uint16{langEnUS, 1200}) // US English, Unicode
	return node("VS_VERSION_INFO", fixed.Bytes(), uint16(fixed.Len()), false,
		node("StringFileInfo", nil, 0, true, table),
		node("VarFileInfo", nil, 0, true, node("Translation", tr.Bytes(), 4, false)))
}

func manifest(version string) []byte {
	return []byte(`<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<assembly xmlns="urn:schemas-microsoft-com:asm.v1" manifestVersion="1.0">
  <assemblyIdentity type="win32" name="Glutton" version="` + version + `"/>
  <description>Glutton download manager</description>
  <trustInfo xmlns="urn:schemas-microsoft-com:asm.v3">
    <security><requestedPrivileges><requestedExecutionLevel level="asInvoker" uiAccess="false"/></requestedPrivileges></security>
  </trustInfo>
  <compatibility xmlns="urn:schemas-microsoft-com:compatibility.v1">
    <application><supportedOS Id="{8e0f7a12-bfb3-4fe8-b9a5-48fd50a15a9a}"/></application>
  </compatibility>
  <application xmlns="urn:schemas-microsoft-com:asm.v3">
    <windowsSettings><longPathAware xmlns="http://schemas.microsoft.com/SMI/2016/WindowsSettings">true</longPathAware></windowsSettings>
  </application>
</assembly>
`)
}

type leaf struct {
	typ, id uint32
	data    []byte
}

// buildRsrc lays out the resource tree (type → id → language → data) and returns the section
// bytes plus the offsets of the data-entry fields that need an image-relative address.
func buildRsrc(leaves []leaf) ([]byte, []uint32) {
	// group leaves by type, keeping ascending type and id order
	var types []uint32
	byType := map[uint32][]leaf{}
	for _, l := range leaves {
		if _, ok := byType[l.typ]; !ok {
			types = append(types, l.typ)
		}
		byType[l.typ] = append(byType[l.typ], l)
	}
	dirSize := func(n int) uint32 { return uint32(16 + 8*n) }
	// offsets
	off := dirSize(len(types)) // root
	typeDir := map[uint32]uint32{}
	for _, t := range types {
		typeDir[t] = off
		off += dirSize(len(byType[t]))
	}
	langDir := map[[2]uint32]uint32{}
	for _, t := range types {
		for _, l := range byType[t] {
			langDir[[2]uint32{t, l.id}] = off
			off += dirSize(1)
		}
	}
	entry := map[[2]uint32]uint32{}
	for _, t := range types {
		for _, l := range byType[t] {
			entry[[2]uint32{t, l.id}] = off
			off += 16
		}
	}
	blob := map[[2]uint32]uint32{}
	for _, t := range types {
		for _, l := range byType[t] {
			off = (off + 7) &^ 7
			blob[[2]uint32{t, l.id}] = off
			off += uint32(len(l.data))
		}
	}
	buf := make([]byte, (off+7)&^7)
	le := binary.LittleEndian
	dir := func(at uint32, n int) {
		le.PutUint16(buf[at+14:], uint16(n)) // NumberOfIdEntries
	}
	dir(0, len(types))
	for i, t := range types {
		e := 16 + 8*uint32(i)
		le.PutUint32(buf[e:], t)
		le.PutUint32(buf[e+4:], typeDir[t]|0x80000000)
		dir(typeDir[t], len(byType[t]))
		for j, l := range byType[t] {
			k := [2]uint32{t, l.id}
			e := typeDir[t] + 16 + 8*uint32(j)
			le.PutUint32(buf[e:], l.id)
			le.PutUint32(buf[e+4:], langDir[k]|0x80000000)
			dir(langDir[k], 1)
			le.PutUint32(buf[langDir[k]+16:], langEnUS)
			le.PutUint32(buf[langDir[k]+20:], entry[k]) // a data entry, not a directory
			le.PutUint32(buf[entry[k]:], blob[k])       // relocated to an RVA by the linker
			le.PutUint32(buf[entry[k]+4:], uint32(len(l.data)))
			copy(buf[blob[k]:], l.data)
		}
	}
	var relocs []uint32
	for _, t := range types {
		for _, l := range byType[t] {
			relocs = append(relocs, entry[[2]uint32{t, l.id}])
		}
	}
	return buf, relocs
}

func coff(machine, relocType uint16, raw []byte, relocs []uint32) []byte {
	var b bytes.Buffer
	le := binary.LittleEndian
	w := func(v any) { binary.Write(&b, le, v) }
	symtab := uint32(20 + 40 + len(raw) + 10*len(relocs))
	// file header
	w(machine)
	w(uint16(1)) // sections
	w(uint32(0)) // timestamp
	w(symtab)
	w(uint32(1)) // symbols
	w(uint16(0)) // optional header size
	w(uint16(0)) // characteristics
	// section header
	b.WriteString(".rsrc\x00\x00\x00")
	w(uint32(0)) // virtual size
	w(uint32(0)) // virtual address
	w(uint32(len(raw)))
	w(uint32(60))            // raw data
	w(uint32(60 + len(raw))) // relocations
	w(uint32(0))             // line numbers
	w(uint16(len(relocs)))
	w(uint16(0))
	w(uint32(0x40000040)) // initialized data, readable
	b.Write(raw)
	for _, r := range relocs {
		w(r)         // where
		w(uint32(0)) // symbol: .rsrc
		w(relocType) // ADDR32NB: image-relative address
	}
	// symbol table: the section symbol
	b.WriteString(".rsrc\x00\x00\x00")
	w(uint32(0)) // value
	w(int16(1))  // section number
	w(uint16(0)) // type
	w(uint8(3))  // storage class: static
	w(uint8(0))  // aux symbols
	w(uint32(4)) // empty string table
	return b.Bytes()
}

func main() {
	version := flag.String("version", "0.0.0", "version to record, like 2.4.0")
	out := flag.String("out", "cmd/glutton", "folder for the .syso files")
	flag.Parse()
	imgs := readICO("packaging/windows/glutton.ico")
	var leaves []leaf
	var grp bytes.Buffer
	binary.Write(&grp, binary.LittleEndian, []uint16{0, 1, uint16(len(imgs))})
	for i, im := range imgs {
		id := uint16(i + 1)
		leaves = append(leaves, leaf{rtIcon, uint32(id), im.data})
		grp.Write([]byte{im.w, im.h, im.colors, 0})
		binary.Write(&grp, binary.LittleEndian, im.planes)
		binary.Write(&grp, binary.LittleEndian, im.bpp)
		binary.Write(&grp, binary.LittleEndian, uint32(len(im.data)))
		binary.Write(&grp, binary.LittleEndian, id)
	}
	leaves = append(leaves, leaf{rtGroupIcon, 1, grp.Bytes()})
	var n [4]int
	for i, p := range strings.SplitN(strings.TrimPrefix(*version, "v"), ".", 4) {
		n[i], _ = strconv.Atoi(strings.TrimFunc(p, func(r rune) bool { return r < '0' || r > '9' }))
	}
	leaves = append(leaves, leaf{rtVersion, 1, versionInfo(*version)})
	leaves = append(leaves, leaf{rtManifest, 1, manifest(fmt.Sprintf("%d.%d.%d.%d", n[0], n[1], n[2], n[3]))})
	raw, relocs := buildRsrc(leaves)
	for _, a := range []struct {
		name           string
		machine, reloc uint16
	}{{"amd64", 0x8664, 0x0003}, {"arm64", 0xAA64, 0x0002}} {
		path := filepath.Join(*out, fmt.Sprintf("rsrc_windows_%s.syso", a.name))
		if err := os.WriteFile(path, coff(a.machine, a.reloc, raw, relocs), 0o644); err != nil {
			panic(err)
		}
		fmt.Println("wrote", path)
	}
}

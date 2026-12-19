package main

import "bufio"
import "encoding/binary"
import "fmt"
import "io"
import "os"
import "path/filepath"
import "sort"
import "bitnsbot/core"

// magic is mainnet's network magic, which precedes every block in a blk file.
var magic = []byte{0xf9, 0xbe, 0xb4, 0xd9}

// maxBlock bounds a record's declared size.
const maxBlock = 8 << 20

// blockFiles lists the blk*.dat files in a Core blocks directory, in number
// order. The blocks in them are not in height order.
func blockFiles(dir string) ([]string, error) {
    var names, err = filepath.Glob(filepath.Join(dir, "blk*.dat"))
    if err != nil { return nil, err }
    if len(names) == 0 {
        return nil, fmt.Errorf("no blk*.dat files in %s", dir)
    }
    sort.Strings(names)
    return names, nil
}

// xorKey reads the obfuscation key beside the block files, all zeros when
// there is none.
func xorKey(dir string) ([]byte, error) {
    var key, err = os.ReadFile(filepath.Join(dir, "xor.dat"))
    if os.IsNotExist(err) { return make([]byte, 8), nil }
    if err != nil { return nil, err }
    if len(key) == 0 { return make([]byte, 8), nil }
    return key, nil
}

// blockReader walks one blk file, returning each block in turn. Byte i of the
// file is XORed with key[i % len(key)].
type blockReader struct {
    r      *bufio.Reader
    f      *os.File
    key    []byte
    offset int64
    buf    []byte
}

func openBlockFile(name string, key []byte) (*blockReader, error) {
    var f, err = os.Open(name)
    if err != nil { return nil, err }
    return &blockReader{r: bufio.NewReaderSize(f, 1<<20), f: f, key: key}, nil
}

func (b *blockReader) Close() error { return b.f.Close() }

// read fills p from the file and undoes the obfuscation.
func (b *blockReader) read(p []byte) error {
    if _, err := io.ReadFull(b.r, p); err != nil { return err }
    if len(b.key) > 0 {
        for i := range p {
            p[i] ^= b.key[(b.offset+int64(i))%int64(len(b.key))]
        }
    }
    b.offset += int64(len(p))
    return nil
}

// next returns the next block's bytes, or nil at the end of the written data.
// The slice is reused between calls.
func (b *blockReader) next() ([]byte, error) {
    var header = make([]byte, 8)
    var err = b.read(header)
    if err == io.EOF || err == io.ErrUnexpectedEOF { return nil, nil }
    if err != nil { return nil, err }
    if string(header[:4]) != string(magic) { return nil, nil }
    var size = binary.LittleEndian.Uint32(header[4:])
    if size == 0 || size > maxBlock {
        return nil, fmt.Errorf("block at offset %d declares %d bytes", b.offset-8, size)
    }
    if cap(b.buf) < int(size) { b.buf = make([]byte, size) }
    b.buf = b.buf[:size]
    if err := b.read(b.buf); err != nil {
        if err == io.EOF || err == io.ErrUnexpectedEOF { return nil, nil }
        return nil, err
    }
    return b.buf, nil
}

// parseBlockOutputs reads a serialized block and returns each transaction's
// outputs, in block order. Everything else is skipped.
func parseBlockOutputs(raw []byte) ([][]core.Payment, bool) {
    var r = &reader{buf: raw}
    r.skip(80)
    var txCount, ok = r.varInt()
    if !ok { return nil, false }
    var result = make([][]core.Payment, txCount)
    for i := uint64(0); i < txCount; i++ {
        var scripts, txOK = skipTxKeepOutputs(r)
        if !txOK { return nil, false }
        result[i] = scripts
    }
    if r.bad { return nil, false }
    return result, true
}

// skipTxKeepOutputs reads one transaction, segwit or not, and returns its
// outputs.
func skipTxKeepOutputs(r *reader) ([]core.Payment, bool) {
    r.skip(4)
    var inCount, ok = r.varInt()
    if !ok { return nil, false }
    var segwit bool
    if inCount == 0 {
        segwit = true
        r.skip(1)
        inCount, ok = r.varInt()
        if !ok { return nil, false }
    }
    for i := uint64(0); i < inCount; i++ {
        r.skip(36)
        var scriptLen, lenOK = r.varInt()
        if !lenOK { return nil, false }
        r.skip(int(scriptLen))
        r.skip(4)
    }
    var outCount, outOK = r.varInt()
    if !outOK { return nil, false }
    var scripts = make([]core.Payment, 0, outCount)
    for i := uint64(0); i < outCount; i++ {
        var sat, satOK = r.value()
        if !satOK { return nil, false }
        var scriptLen, lenOK = r.varInt()
        if !lenOK { return nil, false }
        var script, scriptOK = r.bytes(int(scriptLen))
        if !scriptOK { return nil, false }
        scripts = append(scripts, core.Payment{Script: script, Sat: sat})
    }
    if segwit {
        for i := uint64(0); i < inCount; i++ {
            var itemCount, itemOK = r.varInt()
            if !itemOK { return nil, false }
            for j := uint64(0); j < itemCount; j++ {
                var itemLen, ilOK = r.varInt()
                if !ilOK { return nil, false }
                r.skip(int(itemLen))
            }
        }
    }
    r.skip(4)
    return scripts, true
}

// reader reads a serialized block's primitive fields.
type reader struct {
    buf []byte
    pos int
    bad bool
}

func (r *reader) skip(n int) {
    if n < 0 || r.pos+n > len(r.buf) { r.bad = true; return }
    r.pos += n
}

func (r *reader) bytes(n int) ([]byte, bool) {
    if n < 0 || r.pos+n > len(r.buf) { r.bad = true; return nil, false }
    var out = r.buf[r.pos : r.pos+n]
    r.pos += n
    return out, true
}

// value reads an output's 8-byte little-endian satoshi amount.
func (r *reader) value() (int64, bool) {
    var b, ok = r.bytes(8)
    if !ok { return 0, false }
    return int64(binary.LittleEndian.Uint64(b)), true
}

func (r *reader) varInt() (uint64, bool) {
    var first, ok = r.bytes(1)
    if !ok { return 0, false }
    switch first[0] {
    case 0xfd:
        var b, ok = r.bytes(2)
        if !ok { return 0, false }
        return uint64(binary.LittleEndian.Uint16(b)), true
    case 0xfe:
        var b, ok = r.bytes(4)
        if !ok { return 0, false }
        return uint64(binary.LittleEndian.Uint32(b)), true
    case 0xff:
        var b, ok = r.bytes(8)
        if !ok { return 0, false }
        return binary.LittleEndian.Uint64(b), true
    default:
        return uint64(first[0]), true
    }
}

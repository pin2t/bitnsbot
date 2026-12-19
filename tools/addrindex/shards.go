package main

import "bufio"
import "encoding/binary"
import "fmt"
import "io"
import "os"
import "path/filepath"

// shards splits balance movements into files by a hash of the script, so each
// file holds every movement of its scripts and can be summed on its own.
type shards struct {
    dir     string
    files   []*os.File
    writers []*bufio.Writer
    scratch [binary.MaxVarintLen64]byte
    times   bool
    records int64
    bytes   int64
}

// shardName is the file of shard i.
func shardName(dir string, i int) string { return filepath.Join(dir, fmt.Sprintf("%04d.mv", i)) }

// newShards creates count empty shard files under dir, each with a write
// buffer of bufKB.
func newShards(dir string, count, bufKB int) (*shards, error) {
    return openShards(dir, count, bufKB, false)
}

// newTimedShards is newShards with a time in every record.
func newTimedShards(dir string, count, bufKB int) (*shards, error) {
    return openShards(dir, count, bufKB, true)
}

func openShards(dir string, count, bufKB int, times bool) (*shards, error) {
    if err := os.MkdirAll(dir, 0755); err != nil { return nil, err }
    var s = &shards{dir: dir, times: times}
    for i := 0; i < count; i++ {
        var f, err = os.Create(shardName(dir, i))
        if err != nil {
            s.close()
            return nil, err
        }
        s.files = append(s.files, f)
        s.writers = append(s.writers, bufio.NewWriterSize(f, bufKB<<10))
    }
    return s, nil
}

// put records that a script's balance moved by sat. A record is the script's
// length, the script and the amount, with varint numbers.
func (s *shards) put(script string, sat int64) error { return s.putAt(script, sat, 0) }

// putAt is put with the block time of the movement, kept only by timed shards.
func (s *shards) putAt(script string, sat, when int64) error {
    var w = s.writers[fnvHash(script)%uint64(len(s.writers))]
    var n = binary.PutUvarint(s.scratch[:], uint64(len(script)))
    if _, err := w.Write(s.scratch[:n]); err != nil { return err }
    if _, err := w.WriteString(script); err != nil { return err }
    var m = binary.PutVarint(s.scratch[:], sat)
    if _, err := w.Write(s.scratch[:m]); err != nil { return err }
    s.records++
    s.bytes += int64(n + len(script) + m)
    if !s.times { return nil }
    var k = binary.PutUvarint(s.scratch[:], uint64(when))
    if _, err := w.Write(s.scratch[:k]); err != nil { return err }
    s.bytes += int64(k)
    return nil
}

// each reads one shard back, calling f for every movement. The script is
// reused between calls.
func (s *shards) each(i int, f func(script []byte, sat int64) error) error {
    return s.eachAt(i, func(script []byte, sat, when int64) error { return f(script, sat) })
}

// eachAt is each with the time putAt wrote, zero on a shard without times.
func (s *shards) eachAt(i int, f func(script []byte, sat, when int64) error) error {
    if err := s.writers[i].Flush(); err != nil { return err }
    var file, err = os.Open(shardName(s.dir, i))
    if err != nil { return err }
    defer file.Close()
    var r = bufio.NewReaderSize(file, 1<<20)
    var script = make([]byte, 64)
    for {
        var length, lerr = binary.ReadUvarint(r)
        if lerr == io.EOF { return nil }
        if lerr != nil { return fmt.Errorf("shard %d: %w", i, lerr) }
        if int(length) > cap(script) { script = make([]byte, length) }
        script = script[:length]
        if _, rerr := io.ReadFull(r, script); rerr != nil { return fmt.Errorf("shard %d: %w", i, rerr) }
        var sat, serr = binary.ReadVarint(r)
        if serr != nil { return fmt.Errorf("shard %d: %w", i, serr) }
        var when uint64
        if s.times {
            var terr error
            if when, terr = binary.ReadUvarint(r); terr != nil { return fmt.Errorf("shard %d: %w", i, terr) }
        }
        if err := f(script, sat, int64(when)); err != nil { return err }
    }
}

// done deletes a shard's file once it has been summed.
func (s *shards) done(i int) error {
    if s.files[i] == nil { return nil }
    var err = s.files[i].Close()
    s.files[i] = nil
    if rerr := os.Remove(shardName(s.dir, i)); err == nil { err = rerr }
    return err
}

// flush writes every buffer to its file, so the records can be read back.
func (s *shards) flush() error {
    for _, w := range s.writers {
        if err := w.Flush(); err != nil { return err }
    }
    return nil
}

func (s *shards) close() {
    for i := range s.files {
        if s.files[i] == nil { continue }
        s.writers[i].Flush()
        s.files[i].Close()
        s.files[i] = nil
    }
}

// remove deletes the whole working directory.
func (s *shards) remove() {
    s.close()
    os.RemoveAll(s.dir)
}

// fnvHash is FNV-1a over a string. It spreads scripts over the shards.
func fnvHash(script string) uint64 {
    var h uint64 = 14695981039346656037
    for i := 0; i < len(script); i++ {
        h ^= uint64(script[i])
        h *= 1099511628211
    }
    return h
}

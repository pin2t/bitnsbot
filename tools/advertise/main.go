// Command advertise announces a Bitcoin node's address to known peers. It
// reads the peers from a peers.json or peers.dat file, and for every IPv4 one
// performs the P2P version/verack handshake and sends an addr message.
package main

import "bytes"
import "crypto/rand"
import "crypto/sha256"
import "encoding/binary"
import "encoding/json"
import "flag"
import "fmt"
import "io"
import "net"
import "os"
import "strconv"
import "strings"
import "sync"
import "sync/atomic"
import "time"
import "bitnsbot/logging"

var peersPath = flag.String("peers", "", "path to btcd's peers.json (optional)")
var corePeersPath = flag.String("corepeers", "", "path to Bitcoin Core's peers.dat (optional)")
var advertised = flag.String("advertise", "5.181.105.56:8333", "the address to advertise to every peer")
var workers = flag.Int("workers", 64, "how many peers to contact concurrently")
var timeout = flag.Duration("timeout", 10*time.Second, "dial and I/O timeout per peer")
var limit = flag.Int("limit", 0, "contact at most this many peers (0 = all of them)")
var liveOnly = flag.Bool("live", false, "only contact peers btcd has successfully connected to before; most of peers.json is unverified gossip that never answers")
var verbose = flag.Int("verbose", 0, "log verbosity: 0=summary and errors, 1=+one line per peer")

// mainnetMagic prefixes every message on Bitcoin mainnet.
const mainnetMagic = 0xd9b4bef9

const protocolVersion = 70016
const userAgent = "/bitnsbot-advertise:0.1/"

// advertisedServices is what the advertised node is said to offer:
// NODE_NETWORK and NODE_WITNESS.
const advertisedServices = 1 | 8

// maxPayload bounds what is read from a peer.
const maxPayload = 4 << 20

// message wraps a payload in the Bitcoin message envelope: magic, padded
// command, length and checksum.
func message(command string, payload []byte) []byte {
    var buf = make([]byte, 24+len(payload))
    binary.LittleEndian.PutUint32(buf[0:4], mainnetMagic)
    copy(buf[4:16], command)
    binary.LittleEndian.PutUint32(buf[16:20], uint32(len(payload)))
    var first = sha256.Sum256(payload)
    var second = sha256.Sum256(first[:])
    copy(buf[20:24], second[:4])
    copy(buf[24:], payload)
    return buf
}

// netAddress encodes a 26-byte network address: services, IPv4-mapped IP and
// port.
func netAddress(services uint64, ip net.IP, port uint16) []byte {
    var b = make([]byte, 26)
    binary.LittleEndian.PutUint64(b[0:8], services)
    copy(b[8:24], ip.To16())
    binary.BigEndian.PutUint16(b[24:26], port)
    return b
}

func nonce() uint64 {
    var b [8]byte
    rand.Read(b[:])
    return binary.LittleEndian.Uint64(b[:])
}

// versionPayload builds our version message, claiming no services and asking
// for no transactions.
func versionPayload(remote net.IP, port uint16) []byte {
    var b = new(bytes.Buffer)
    binary.Write(b, binary.LittleEndian, int32(protocolVersion))
    binary.Write(b, binary.LittleEndian, uint64(0))
    binary.Write(b, binary.LittleEndian, time.Now().Unix())
    b.Write(netAddress(0, remote, port))
    b.Write(netAddress(0, net.IPv4zero, 0))
    binary.Write(b, binary.LittleEndian, nonce())
    b.WriteByte(byte(len(userAgent)))
    b.WriteString(userAgent)
    binary.Write(b, binary.LittleEndian, int32(0))
    b.WriteByte(0)
    return b.Bytes()
}

// addrPayload builds an addr message with one entry, last seen now.
func addrPayload(ip net.IP, port uint16) []byte {
    var b = new(bytes.Buffer)
    b.WriteByte(1)
    binary.Write(b, binary.LittleEndian, uint32(time.Now().Unix()))
    b.Write(netAddress(advertisedServices, ip, port))
    return b.Bytes()
}

func readMessage(conn net.Conn) (command string, payload []byte, err error) {
    var header [24]byte
    if _, err := io.ReadFull(conn, header[:]); err != nil { return "", nil, err }
    if binary.LittleEndian.Uint32(header[0:4]) != mainnetMagic {
        return "", nil, fmt.Errorf("message with wrong network magic")
    }
    var length = binary.LittleEndian.Uint32(header[16:20])
    if length > maxPayload {
        return "", nil, fmt.Errorf("oversized %d-byte payload", length)
    }
    payload = make([]byte, length)
    if _, err := io.ReadFull(conn, payload); err != nil { return "", nil, err }
    return strings.TrimRight(string(header[4:16]), "\x00"), payload, nil
}

// announce completes the handshake with one peer and sends it the addr
// message. Other messages from the peer are ignored.
func announce(peer string, ip net.IP, port uint16, advIP net.IP, advPort uint16) error {
    var conn, err = net.DialTimeout("tcp", peer, *timeout)
    if err != nil { return err }
    defer conn.Close()
    if err := conn.SetDeadline(time.Now().Add(*timeout)); err != nil { return err }
    if _, err := conn.Write(message("version", versionPayload(ip, port))); err != nil { return err }
    var gotVersion, gotVerack bool
    for !gotVersion || !gotVerack {
        var command, _, err = readMessage(conn)
        if err != nil { return err }
        switch command {
        case "version":
            gotVersion = true
            if _, err := conn.Write(message("verack", nil)); err != nil { return err }
        case "verack":
            gotVerack = true
        }
    }
    if _, err := conn.Write(message("addr", addrPayload(advIP, advPort))); err != nil { return err }
    return nil
}

// neverConnected is the LastSuccess of an address that was never reached.
const neverConnected = -62135596800

// ipv4Peers returns the IPv4 peers in a peers.json, with liveOnly only those
// that have answered before.
func ipv4Peers(path string, liveOnly bool) ([]string, error) {
    var data, err = os.ReadFile(path)
    if err != nil { return nil, err }
    var file struct {
        Addresses []struct {
            Addr        string
            LastSuccess int64
        }
    }
    if err := json.Unmarshal(data, &file); err != nil { return nil, err }
    var peers []string
    for _, a := range file.Addresses {
        if liveOnly && a.LastSuccess == neverConnected { continue }
        if ip, _, err := splitAddr(a.Addr); err == nil && ip.To4() != nil {
            peers = append(peers, a.Addr)
        }
    }
    return peers, nil
}

// corePeers returns the IPv4 peers in Bitcoin Core's peers.dat: a 32-byte key,
// the counts of new and tried entries, and then a 34-byte record per entry.
func corePeers(path string) ([]string, error) {
    var data, err = os.ReadFile(path)
    if err != nil {
        return nil, err
    }
    if len(data) < 40 {
        return nil, fmt.Errorf("%s: too small for a peers.dat (%d bytes)", path, len(data))
    }
    var nNew = binary.LittleEndian.Uint32(data[32:36])
    var nTried = binary.LittleEndian.Uint32(data[36:40])
    var total = int(nNew + nTried)
    const entrySize = 34
    var off = 40
    var peers []string
    for i := 0; i < total; i++ {
        if off+entrySize > len(data) {
            break
        }
        var ip = net.IP(data[off+16 : off+32])
        var port = binary.BigEndian.Uint16(data[off+32 : off+34])
        off += entrySize
        if ip4 := ip.To4(); ip4 != nil {
            peers = append(peers, net.JoinHostPort(ip4.String(), strconv.Itoa(int(port))))
        }
    }
    return peers, nil
}

func splitAddr(addr string) (net.IP, uint16, error) {
    var host, portText, err = net.SplitHostPort(addr)
    if err != nil { return nil, 0, err }
    var ip = net.ParseIP(host)
    if ip == nil { return nil, 0, fmt.Errorf("%q is not an IP address", host) }
    var port, perr = strconv.ParseUint(portText, 10, 16)
    if perr != nil { return nil, 0, perr }
    return ip, uint16(port), nil
}

func main() {
    flag.Parse()
    logging.SetVerbose(*verbose)
    var advIP, advPort, err = splitAddr(*advertised)
    if err != nil {
        logging.Fatal("-advertise %q: %v", *advertised, err)
    }
    if *peersPath == "" && *corePeersPath == "" {
        logging.Fatal("at least one of -peers or -corepeers is required")
    }
    var peers []string
    var from []string
    if *peersPath != "" {
        var p, err = ipv4Peers(*peersPath, *liveOnly)
        if err != nil {
            logging.Fatal("read %s: %v", *peersPath, err)
        }
        peers = p
        from = append(from, *peersPath)
    }
    if *corePeersPath != "" {
        var dps, derr = corePeers(*corePeersPath)
        if derr != nil {
            logging.Fatal("read %s: %v", *corePeersPath, derr)
        }
        var seen = make(map[string]bool, len(peers)+len(dps))
        for _, p := range peers {
            seen[p] = true
        }
        for _, p := range dps {
            if !seen[p] {
                seen[p] = true
                peers = append(peers, p)
            }
        }
        from = append(from, *corePeersPath)
    }
    if *limit > 0 && len(peers) > *limit {
        peers = peers[:*limit]
    }
    logging.Status("advertising %s to %d IPv4 peers from %s", *advertised, len(peers), strings.Join(from, ", "))
    var announced, failed atomic.Int64
    var began = time.Now()
    var wg sync.WaitGroup
    var sem = make(chan struct{}, *workers)
    for _, peer := range peers {
        wg.Add(1)
        sem <- struct{}{}
        go func(peer string) {
            defer wg.Done()
            defer func() { <-sem }()
            var ip, port, err = splitAddr(peer)
            if err != nil {
                failed.Add(1)
                return
            }
            if err := announce(peer, ip, port, advIP, advPort); err != nil {
                failed.Add(1)
                logging.Info("%s: %v", peer, err)
                return
            }
            announced.Add(1)
            logging.Info("%s: advertised", peer)
        }(peer)
    }
    wg.Wait()
    logging.Status("advertised to %d peers, %d unreachable, in %s",
        announced.Load(), failed.Load(), time.Since(began).Round(time.Second))
}

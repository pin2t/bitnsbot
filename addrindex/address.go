package addrindex

import "bytes"
import "crypto/sha256"
import "encoding/binary"
import "math/bits"
import "strings"

// Address encoding and decoding: a scriptPubKey to the address it pays
// (Address), and an address back to the key a script is matched by (Decode).
// It covers base58check, bech32 and bech32m, for mainnet.

const base58Alphabet = "123456789ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz"

// The mainnet version bytes and bech32 human-readable part.
const p2pkhVersion = 0x00
const p2shVersion = 0x05
const hrp = "bc"

// Address returns the address a scriptPubKey pays to, or "" when it pays to
// none. A P2PK script gives the P2PKH address of its key.
func Address(script []byte) string {
    switch {
    case len(script) == 25 && script[0] == 0x76 && script[1] == 0xa9 && script[2] == 20 &&
        script[23] == 0x88 && script[24] == 0xac:
        return base58Check(p2pkhVersion, script[3:23])
    case len(script) == 23 && script[0] == 0xa9 && script[1] == 20 && script[22] == 0x87:
        return base58Check(p2shVersion, script[2:22])
    case len(script) == 35 && script[0] == 33 && script[34] == 0xac:
        return base58Check(p2pkhVersion, Hash160(script[1:34]))
    case len(script) == 67 && script[0] == 65 && script[66] == 0xac:
        return base58Check(p2pkhVersion, Hash160(script[1:66]))
    }
    if version, program, ok := witness(script); ok {
        return segwit(version, program)
    }
    return ""
}

// witness splits a witness program script into its version and program.
func witness(script []byte) (version byte, program []byte, ok bool) {
    if len(script) < 4 || len(script) > 42 { return 0, nil, false }
    var op = script[0]
    switch {
    case op == 0x00:
        version = 0
    case op >= 0x51 && op <= 0x60:
        version = op - 0x50
    default:
        return 0, nil, false
    }
    var n = int(script[1])
    if n < 2 || n > 40 || len(script) != n+2 { return 0, nil, false }
    if version == 0 && n != 20 && n != 32 { return 0, nil, false }
    return version, script[2:], true
}

// base58Check encodes a version byte and payload as a legacy address, with its
// checksum.
func base58Check(version byte, payload []byte) string {
    var full = make([]byte, 0, 1+len(payload)+4)
    full = append(full, version)
    full = append(full, payload...)
    var first = sha256.Sum256(full)
    var second = sha256.Sum256(first[:])
    full = append(full, second[:4]...)
    return base58(full)
}

// base58 encodes b in base58, each leading zero byte as a '1'.
func base58(b []byte) string {
    var digits = []byte{0}
    for _, c := range b {
        var carry = int(c)
        for i := range digits {
            carry += int(digits[i]) << 8
            digits[i] = byte(carry % 58)
            carry /= 58
        }
        for carry > 0 {
            digits = append(digits, byte(carry%58))
            carry /= 58
        }
    }
    var out = make([]byte, 0, len(digits)+len(b))
    for _, c := range b {
        if c != 0 { break }
        out = append(out, base58Alphabet[0])
    }
    for i := len(digits) - 1; i >= 0; i-- {
        out = append(out, base58Alphabet[digits[i]])
    }
    return string(out)
}

const charset = "qpzry9x8gf2tvdw0s3jn54khce6mua7l"

// segwit encodes a witness program as bech32 for version 0 and bech32m for
// later ones.
func segwit(version byte, program []byte) string {
    var data = append([]byte{version}, convertBits(program, 8, 5, true)...)
    var constant = 1
    if version > 0 { constant = 0x2bc830a3 }
    var out = hrp + "1"
    for _, d := range data { out += string(charset[d]) }
    for _, d := range checksum(data, constant) { out += string(charset[d]) }
    return out
}

// convertBits regroups data from groups of from bits into groups of to bits.
func convertBits(data []byte, from, to uint, pad bool) []byte {
    var acc, bits uint
    var out []byte
    var max = byte(1<<to - 1)
    for _, b := range data {
        acc = acc<<from | uint(b)
        bits += from
        for bits >= to {
            bits -= to
            out = append(out, byte(acc>>bits)&max)
        }
    }
    if pad && bits > 0 { out = append(out, byte(acc<<(to-bits))&max) }
    return out
}

func checksum(data []byte, constant int) []byte {
    var values = append(expandHRP(), data...)
    values = append(values, 0, 0, 0, 0, 0, 0)
    var mod = polymod(values) ^ constant
    var out = make([]byte, 6)
    for i := range out { out[i] = byte(mod>>uint(5*(5-i))) & 31 }
    return out
}

func expandHRP() []byte {
    var out []byte
    for i := 0; i < len(hrp); i++ { out = append(out, hrp[i]>>5) }
    out = append(out, 0)
    for i := 0; i < len(hrp); i++ { out = append(out, hrp[i]&31) }
    return out
}

func polymod(values []byte) int {
    var gen = []int{0x3b6a57b2, 0x26508e6d, 0x1ea119fa, 0x3d4233dd, 0x2a1462b3}
    var chk = 1
    for _, v := range values {
        var top = chk >> 25
        chk = (chk&0x1ffffff)<<5 ^ int(v)
        for i := 0; i < 5; i++ {
            if top>>uint(i)&1 == 1 { chk ^= gen[i] }
        }
    }
    return chk
}

// Hash160 is RIPEMD-160 of SHA-256, the hash of a public key in an address.
func Hash160(b []byte) []byte {
    var sum = sha256.Sum256(b)
    return ripemd160(sum[:])
}

// The form bytes of a lookup key: one byte naming the form, followed by the
// payload the address carries. Key reads such a key from a script and Decode
// from an address.
const keyP2PKH = 0x00
const keyP2SH = 0x05

// keyWitness is the form byte of a witness version, with the high bit set.
func keyWitness(version byte) byte { return 0x80 | version }

// Key is the lookup key for a scriptPubKey. ok is false when the script pays
// to no address.
func Key(script []byte) (string, bool) {
    switch {
    case len(script) == 25 && script[0] == 0x76 && script[1] == 0xa9 && script[2] == 20 &&
        script[23] == 0x88 && script[24] == 0xac:
        return string(append([]byte{keyP2PKH}, script[3:23]...)), true
    case len(script) == 23 && script[0] == 0xa9 && script[1] == 20 && script[22] == 0x87:
        return string(append([]byte{keyP2SH}, script[2:22]...)), true
    case len(script) == 35 && script[0] == 33 && script[34] == 0xac:
        return string(append([]byte{keyP2PKH}, Hash160(script[1:34])...)), true
    case len(script) == 67 && script[0] == 65 && script[66] == 0xac:
        return string(append([]byte{keyP2PKH}, Hash160(script[1:66])...)), true
    }
    if version, program, ok := witness(script); ok {
        return string(append([]byte{keyWitness(version)}, program...)), true
    }
    return "", false
}

// Decode turns an address into the lookup key of a script paying it, and names
// its form.
func Decode(addr string) (key string, kind string, ok bool) {
    if strings.HasPrefix(addr, hrp+"1") || strings.HasPrefix(addr, strings.ToUpper(hrp)+"1") {
        var version, program, vok = decodeSegwit(strings.ToLower(addr))
        if !vok { return "", "", false }
        var name = "segwit"
        if version >= 1 { name = "taproot" }
        return string(append([]byte{keyWitness(version)}, program...)), name, true
    }
    var version, payload, bok = base58CheckDecode(addr)
    if !bok || len(payload) != 20 { return "", "", false }
    switch version {
    case p2pkhVersion: return string(append([]byte{keyP2PKH}, payload...)), "p2pkh", true
    case p2shVersion:  return string(append([]byte{keyP2SH}, payload...)), "p2sh", true
    }
    return "", "", false
}

func base58CheckDecode(s string) (version byte, payload []byte, ok bool) {
    var full, dok = base58Decode(s)
    if !dok || len(full) < 5 { return 0, nil, false }
    var body, sum = full[:len(full)-4], full[len(full)-4:]
    var first = sha256.Sum256(body)
    var second = sha256.Sum256(first[:])
    if !bytes.Equal(sum, second[:4]) { return 0, nil, false }
    return body[0], body[1:], true
}

func base58Decode(s string) ([]byte, bool) {
    var num = []byte{0}
    for i := 0; i < len(s); i++ {
        var digit = strings.IndexByte(base58Alphabet, s[i])
        if digit < 0 { return nil, false }
        var carry = digit
        for j := range num {
            carry += int(num[j]) * 58
            num[j] = byte(carry)
            carry >>= 8
        }
        for carry > 0 {
            num = append(num, byte(carry))
            carry >>= 8
        }
    }
    var out []byte
    for i := 0; i < len(s) && s[i] == base58Alphabet[0]; i++ { out = append(out, 0) }
    for i := len(num) - 1; i >= 0; i-- { out = append(out, num[i]) }
    return out, true
}

// decodeSegwit decodes a bech32 or bech32m address, whichever its version
// calls for, and checks its checksum.
func decodeSegwit(addr string) (version byte, program []byte, ok bool) {
    var sep = strings.LastIndexByte(addr, '1')
    if sep < 0 || addr[:sep] != hrp || len(addr) < sep+8 { return 0, nil, false }
    var data []byte
    for i := sep + 1; i < len(addr); i++ {
        var d = strings.IndexByte(charset, addr[i])
        if d < 0 { return 0, nil, false }
        data = append(data, byte(d))
    }
    version = data[0]
    if version > 16 { return 0, nil, false }
    var constant = 1
    if version > 0 { constant = 0x2bc830a3 }
    var values = append(expandHRP(), data...)
    if polymod(values) != constant { return 0, nil, false }
    program = convertBits(data[1:len(data)-6], 5, 8, false)
    if len(program) < 2 || len(program) > 40 { return 0, nil, false }
    if version == 0 && len(program) != 20 && len(program) != 32 { return 0, nil, false }
    return version, program, true
}

// RIPEMD-160, which the standard library does not have.

// the message word each round reads, in the left and right lines
var rmdLeft = [80]int{
    0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15,
    7, 4, 13, 1, 10, 6, 15, 3, 12, 0, 9, 5, 2, 14, 11, 8,
    3, 10, 14, 4, 9, 15, 8, 1, 2, 7, 0, 6, 13, 11, 5, 12,
    1, 9, 11, 10, 0, 8, 12, 4, 13, 3, 7, 15, 14, 5, 6, 2,
    4, 0, 5, 9, 7, 12, 2, 10, 14, 1, 3, 8, 11, 6, 15, 13,
}

var rmdRight = [80]int{
    5, 14, 7, 0, 9, 2, 11, 4, 13, 6, 15, 8, 1, 10, 3, 12,
    6, 11, 3, 7, 0, 13, 5, 10, 14, 15, 8, 12, 4, 9, 1, 2,
    15, 5, 1, 3, 7, 14, 6, 9, 11, 8, 12, 2, 10, 0, 4, 13,
    8, 6, 4, 1, 3, 11, 15, 0, 5, 12, 2, 13, 9, 7, 10, 14,
    12, 15, 10, 4, 1, 5, 8, 7, 6, 2, 13, 14, 0, 3, 9, 11,
}

// how far each round rotates, in the left and right lines
var rmdShiftLeft = [80]uint{
    11, 14, 15, 12, 5, 8, 7, 9, 11, 13, 14, 15, 6, 7, 9, 8,
    7, 6, 8, 13, 11, 9, 7, 15, 7, 12, 15, 9, 11, 7, 13, 12,
    11, 13, 6, 7, 14, 9, 13, 15, 14, 8, 13, 6, 5, 12, 7, 5,
    11, 12, 14, 15, 14, 15, 9, 8, 9, 14, 5, 6, 8, 6, 5, 12,
    9, 15, 5, 11, 6, 8, 13, 12, 5, 12, 13, 14, 11, 8, 5, 6,
}

var rmdShiftRight = [80]uint{
    8, 9, 9, 11, 13, 15, 15, 5, 7, 7, 8, 11, 14, 14, 12, 6,
    9, 13, 15, 7, 12, 8, 9, 11, 7, 7, 12, 7, 6, 15, 13, 11,
    9, 7, 15, 11, 8, 6, 6, 14, 12, 13, 5, 14, 13, 13, 7, 5,
    15, 5, 8, 11, 14, 14, 6, 14, 6, 9, 12, 9, 12, 5, 15, 8,
    8, 5, 12, 9, 12, 5, 14, 6, 8, 13, 6, 5, 15, 13, 11, 11,
}

var rmdKLeft = [5]uint32{0x00000000, 0x5a827999, 0x6ed9eba1, 0x8f1bbcdc, 0xa953fd4e}
var rmdKRight = [5]uint32{0x50a28be6, 0x5c4dd124, 0x6d703ef3, 0x7a6d76e9, 0x00000000}

// rmdF is the round function for each group of sixteen rounds.
func rmdF(group int, x, y, z uint32) uint32 {
    switch group {
    case 0:
        return x ^ y ^ z
    case 1:
        return (x & y) | (^x & z)
    case 2:
        return (x | ^y) ^ z
    case 3:
        return (x & z) | (y & ^z)
    default:
        return x ^ (y | ^z)
    }
}

// ripemd160 is the RIPEMD-160 hash of msg.
func ripemd160(msg []byte) []byte {
    var h = [5]uint32{0x67452301, 0xefcdab89, 0x98badcfe, 0x10325476, 0xc3d2e1f0}
    var padded = make([]byte, 0, len(msg)+72)
    padded = append(padded, msg...)
    padded = append(padded, 0x80)
    for len(padded)%64 != 56 { padded = append(padded, 0) }
    var length = make([]byte, 8)
    binary.LittleEndian.PutUint64(length, uint64(len(msg))*8)
    padded = append(padded, length...)
    var x [16]uint32
    for block := 0; block < len(padded); block += 64 {
        for i := 0; i < 16; i++ {
            x[i] = binary.LittleEndian.Uint32(padded[block+i*4:])
        }
        var a, b, c, d, e = h[0], h[1], h[2], h[3], h[4]
        var aa, bb, cc, dd, ee = h[0], h[1], h[2], h[3], h[4]
        for i := 0; i < 80; i++ {
            var group = i / 16
            var t = bits.RotateLeft32(a+rmdF(group, b, c, d)+x[rmdLeft[i]]+rmdKLeft[group],
                int(rmdShiftLeft[i])) + e
            a, e, d, c, b = e, d, bits.RotateLeft32(c, 10), b, t
            t = bits.RotateLeft32(aa+rmdF(4-group, bb, cc, dd)+x[rmdRight[i]]+rmdKRight[group],
                int(rmdShiftRight[i])) + ee
            aa, ee, dd, cc, bb = ee, dd, bits.RotateLeft32(cc, 10), bb, t
        }
        var t = h[1] + c + dd
        h[1] = h[2] + d + ee
        h[2] = h[3] + e + aa
        h[3] = h[4] + a + bb
        h[4] = h[0] + b + cc
        h[0] = t
    }
    var out = make([]byte, 20)
    for i, v := range h { binary.LittleEndian.PutUint32(out[i*4:], v) }
    return out
}

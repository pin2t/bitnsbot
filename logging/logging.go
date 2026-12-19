package logging

import "fmt"
import "log"
import "os"
import "strconv"
import "strings"
import "syscall"

// verbose is the log level: 0 for errors, warnings and status lines, 1 adds
// INFO, 2 adds NET and DB.
var verbose int

// journal is whether the log goes straight to the systemd journal. If so, each
// line starts with its syslog priority and has no timestamp.
var journal = toJournal(os.Getenv("JOURNAL_STREAM"), os.Stderr)

func init() {
    if journal { log.SetFlags(0) }
}

// toJournal reports whether f is the stream JOURNAL_STREAM names
// ("device:inode").
func toJournal(stream string, f *os.File) bool {
    var dev, ino, ok = strings.Cut(stream, ":")
    if !ok { return false }
    var st syscall.Stat_t
    if err := syscall.Fstat(int(f.Fd()), &st); err != nil { return false }
    return dev == strconv.FormatUint(uint64(st.Dev), 10) && ino == strconv.FormatUint(st.Ino, 10)
}

// pri is the syslog priority prefix for level, "" when the log is not the
// journal.
func pri(level string) string {
    if journal { return level }
    return ""
}

func SetVerbose(v int) { verbose = v }
func Err(format string, args ...any)    { log.Printf(pri("<3>")+"[ERR] "+format, args...) }
func Warn(format string, args ...any)   { log.Printf(pri("<4>")+"[WARN] "+format, args...) }
func Status(format string, args ...any) { log.Printf(pri("<5>")+format, args...) }
func Fatal(format string, args ...any)  { log.Fatalf(pri("<3>")+"[ERR] "+format, args...) }

func Info(format string, args ...any) {
    if verbose >= 1 { log.Printf(pri("<6>")+"[INFO] "+format, args...) }
}

// maxChars is the most of a NET or DB message that is logged.
const maxChars = 150

// cut shortens a message to maxChars characters followed by "...".
func cut(msg string) string {
    var n = 0
    for i := range msg {
        if n == maxChars { return msg[:i] + "..." }
        n++
    }
    return msg
}

func Net(format string, args ...any) {
    if verbose >= 2 { log.Print(pri("<7>") + "[NET] " + cut(fmt.Sprintf(format, args...))) }
}

// Db logs a message at DB level, on one line.
func Db(format string, args ...any) {
    if verbose >= 2 { log.Print(pri("<7>") + "[DB] " + cut(strings.Join(strings.Fields(fmt.Sprintf(format, args...)), " "))) }
}

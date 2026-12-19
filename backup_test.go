package main

import "fmt"
import "os"
import "path/filepath"
import "strings"
import "testing"
import "time"
import "database/sql"
import _ "modernc.org/sqlite"
import "bitnsbot/watches"

// openBackupDB opens a database holding one watch.
func openBackupDB(t *testing.T) {
    if err := openTestDB(filepath.Join(t.TempDir(), "watches.db")); err != nil {
        t.Fatalf("openTestDB: %v", err)
    }
    t.Cleanup(func() { closeDB() })
    if err := watches.Add("tg", 7, "1A1zP1eP5QGefi2DMPTfTL5SLmv7DivfNa", "Savings", nil); err != nil {
        t.Fatalf("seed watch: %v", err)
    }
}

// readBackup opens a backup file as a database and returns its watches.
func readBackup(t *testing.T, path string) []string {
    var copied, err = sql.Open("sqlite", "file:"+path+"?mode=ro")
    if err != nil {
        t.Fatalf("open backup: %v", err)
    }
    defer copied.Close()
    var rows, qerr = copied.Query("select chat, addr, alias from watches order by chat, addr")
    if qerr != nil {
        t.Fatalf("read backup: %v", qerr)
    }
    defer rows.Close()
    var got []string
    for rows.Next() {
        var chat int64
        var addr, alias string
        if err := rows.Scan(&chat, &addr, &alias); err != nil { t.Fatal(err) }
        got = append(got, fmt.Sprintf("%d,%s %s", chat, addr, alias))
    }
    return got
}

func hasWatch(records []string) bool {
    return len(records) == 1 &&
        strings.Contains(records[0], "1A1zP1eP5QGefi2DMPTfTL5SLmv7DivfNa") &&
        strings.Contains(records[0], "Savings")
}

// A backup is a readable copy, and leaves no temporary file.
func TestBackup(t *testing.T) {
    openBackupDB(t)
    var path = filepath.Join(t.TempDir(), "backup.db")
    backup(path, "", time.Hour)
    if !hasWatch(readBackup(t, path)) {
        t.Fatalf("the watch is not in the backup: %#v", readBackup(t, path))
    }
    if _, err := os.Stat(path + ".tmp"); !os.IsNotExist(err) {
        t.Fatalf("temporary file was left behind: %v", err)
    }
}

// A failed copy keeps the previous backup.
func TestBackupKeepsPreviousOnFailure(t *testing.T) {
    openBackupDB(t)
    var path = filepath.Join(t.TempDir(), "backup.db")
    backup(path, "", time.Hour)
    var before, err = os.Stat(path)
    if err != nil { t.Fatalf("first backup: %v", err) }
    if err := os.Mkdir(path+".tmp", 0700); err != nil { t.Fatalf("block temp path: %v", err) }
    backup(path, "", time.Hour)
    var after, serr = os.Stat(path)
    if serr != nil { t.Fatalf("previous backup was destroyed: %v", serr) }
    if !after.ModTime().Equal(before.ModTime()) || after.Size() != before.Size() {
        t.Fatalf("previous backup was overwritten by a failed copy")
    }
    if !hasWatch(readBackup(t, path)) {
        t.Fatalf("previous backup is no longer intact")
    }
}

// The script runs after the copy and gets its path as $1 and in the
// environment.
func TestBackupScript(t *testing.T) {
    openBackupDB(t)
    var dir = t.TempDir()
    var path = filepath.Join(dir, "backup.db")
    var marker = filepath.Join(dir, "ran")
    backup(path, "printf '%s %s' \"$1\" \"$BACKUP_FILE\" > "+marker, time.Hour)
    var got, err = os.ReadFile(marker)
    if err != nil {
        t.Fatalf("script did not run: %v", err)
    }
    if string(got) != path+" "+path {
        t.Fatalf("script got %q, want the backup path twice (%q)", string(got), path)
    }
}

// A script that hangs is killed at the timeout, together with its children.
func TestBackupScriptTimeout(t *testing.T) {
    openBackupDB(t)
    var saved = backupScriptTimeout
    t.Cleanup(func() { backupScriptTimeout = saved })
    backupScriptTimeout = 200 * time.Millisecond
    var dir = t.TempDir()
    var path = filepath.Join(dir, "backup.db")
    var marker = filepath.Join(dir, "survived")
    var began = time.Now()
    var done = make(chan struct{})
    go func() {
        backup(path, "(sleep 2; echo yes > "+marker+") & wait", time.Hour)
        close(done)
    }()
    select {
    case <-done:
    case <-time.After(10 * time.Second):
        t.Fatal("backup did not return after the script timeout")
    }
    if elapsed := time.Since(began); elapsed > time.Second {
        t.Fatalf("backup took %s; the timeout should have freed it in ~200ms", elapsed)
    }
    time.Sleep(2500 * time.Millisecond)
    if _, err := os.Stat(marker); !os.IsNotExist(err) {
        t.Fatalf("the script's background child outlived the timeout: %v", err)
    }
}

// Without a script nothing is run.
func TestBackupWithoutScript(t *testing.T) {
    openBackupDB(t)
    var path = filepath.Join(t.TempDir(), "backup.db")
    backup(path, "", time.Hour)
    if _, err := os.Stat(path); err != nil {
        t.Fatalf("backup missing: %v", err)
    }
}

// A backup that goes stale while the bot runs is retaken when it comes due.
func TestStartBackupRetakesWhenStale(t *testing.T) {
    openBackupDB(t)
    var path = filepath.Join(t.TempDir(), "backup.db")
    if err := os.WriteFile(path, []byte("previous backup"), 0600); err != nil { t.Fatal(err) }
    var aged = time.Now().Add(-1600 * time.Millisecond)
    if err := os.Chtimes(path, aged, aged); err != nil { t.Fatal(err) }
    var old = backupCheck
    backupCheck = 50 * time.Millisecond
    defer func() { backupCheck = old }()
    var _, stop = startBackup(path, 2*time.Second, "")
    defer stop()
    var deadline = time.Now().Add(1200 * time.Millisecond)
    for time.Now().Before(deadline) {
        if info, err := os.Stat(path); err == nil && info.ModTime().After(aged) {
            if !hasWatch(readBackup(t, path)) {
                t.Fatalf("the retaken backup is not a valid database: %#v", readBackup(t, path))
            }
            return
        }
        time.Sleep(10 * time.Millisecond)
    }
    t.Fatal("a backup that went stale was not retaken before a whole interval had passed")
}

// The check rate is the smaller of an hour and the interval.
func TestBackupCheckRate(t *testing.T) {
    var path = filepath.Join(t.TempDir(), "backup.db")
    if err := os.WriteFile(path, []byte("fresh"), 0600); err != nil { t.Fatal(err) }
    var daily, stopDaily = startBackup(path, 24*time.Hour, "")
    defer stopDaily()
    if daily != time.Hour {
        t.Errorf("a daily backup is checked every %s, want hourly", daily)
    }
    var half, stopHalf = startBackup(path, 30*time.Minute, "")
    defer stopHalf()
    if half != 30*time.Minute {
        t.Errorf("a 30m backup is checked every %s, want every 30m", half)
    }
}

// startBackup copies at once when the backup is missing or stale, and not when
// it is fresh.
func TestStartBackupRunsWhenDue(t *testing.T) {
    openBackupDB(t)
    var path = filepath.Join(t.TempDir(), "backup.db")
    var _, stop = startBackup(path, time.Hour, "")
    var deadline = time.Now().Add(5 * time.Second)
    for time.Now().Before(deadline) {
        if _, err := os.Stat(path); err == nil { break }
        time.Sleep(10 * time.Millisecond)
    }
    var info, err = os.Stat(path)
    if err != nil {
        t.Fatalf("no backup was taken at startup: %v", err)
    }
    var before = info.ModTime()
    stop()
    var _, stopAgain = startBackup(path, time.Hour, "")
    defer stopAgain()
    time.Sleep(300 * time.Millisecond)
    var after, serr = os.Stat(path)
    if serr != nil { t.Fatalf("stat: %v", serr) }
    if !after.ModTime().Equal(before) {
        t.Fatalf("a fresh backup was redone within the interval")
    }
}


func TestRoughly(t *testing.T) {
    for d, want := range map[time.Duration]string{
        110 * time.Minute: "2h", 24 * time.Hour: "24h", 35*time.Minute + 20*time.Second: "35m", 40 * time.Second: "40s",
        time.Hour - time.Second: "1h", time.Minute - 100*time.Millisecond: "1m",
    } {
        if got := roughly(d); got != want { t.Errorf("roughly(%s) = %q, want %q", d, got, want) }
    }
}

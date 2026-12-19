package main

import "context"
import "database/sql"
import "database/sql/driver"
import "fmt"
import "os"
import "os/exec"
import "strings"
import "syscall"
import "time"
import "modernc.org/sqlite"
import "bitnsbot/logging"

// db is the bot's SQLite database, shared by every package that stores
// anything.
var db *sql.DB

// dsn is the data source name for path, with the pragmas every connection
// gets: WAL, synchronous=NORMAL, a busy timeout and foreign keys.
func dsn(path string) string {
    return "file:" + path +
        "?_pragma=journal_mode(WAL)" +
        "&_pragma=synchronous(NORMAL)" +
        "&_pragma=busy_timeout(10000)" +
        "&_pragma=foreign_keys(on)"
}

// openDB opens the SQLite database into db. The tables are created by each
// package's Init.
func openDB(path string) error {
    logging.Db("open %s", path)
    var base, err = sqlite.NewConnector(dsn(path))
    if err != nil { return err }
    var opened = sql.OpenDB(loggedConnector{base})
    opened.SetMaxOpenConns(4)
    opened.SetMaxIdleConns(4)
    if err := opened.Ping(); err != nil { return err }
    db = opened
    return nil
}

// loggedConnector opens connections that log every statement they run at DB
// level.
type loggedConnector struct{ driver.Connector }

func (c loggedConnector) Connect(ctx context.Context) (driver.Conn, error) {
    var conn, err = c.Connector.Connect(ctx)
    if err != nil { return nil, err }
    return loggedConn{conn}, nil
}

// loggedConn is a connection that logs its statements. It delegates every
// optional interface of the sqlite connection, since database/sql silently
// falls back without them.
type loggedConn struct{ driver.Conn }

func (c loggedConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
    logging.Db("%s", query)
    return c.Conn.(driver.ExecerContext).ExecContext(ctx, query, args)
}

func (c loggedConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
    logging.Db("%s", query)
    return c.Conn.(driver.QueryerContext).QueryContext(ctx, query, args)
}

// PrepareContext returns a statement that is logged each time it runs.
func (c loggedConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
    var stmt, err = c.Conn.(driver.ConnPrepareContext).PrepareContext(ctx, query)
    if err != nil { return nil, err }
    return loggedStmt{stmt, query}, nil
}

func (c loggedConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
    return c.Conn.(driver.ConnBeginTx).BeginTx(ctx, opts)
}

func (c loggedConn) Ping(ctx context.Context) error { return c.Conn.(driver.Pinger).Ping(ctx) }

func (c loggedConn) ResetSession(ctx context.Context) error {
    return c.Conn.(driver.SessionResetter).ResetSession(ctx)
}

func (c loggedConn) IsValid() bool { return c.Conn.(driver.Validator).IsValid() }

type loggedStmt struct {
    driver.Stmt
    query string
}

func (s loggedStmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
    logging.Db("%s", s.query)
    return s.Stmt.(driver.StmtExecContext).ExecContext(ctx, args)
}

func (s loggedStmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
    logging.Db("%s", s.query)
    return s.Stmt.(driver.StmtQueryContext).QueryContext(ctx, args)
}

func closeDB() error {
    if db == nil { return nil }
    var err = db.Close()
    db = nil
    return err
}

// backupScriptTimeout bounds how long the post-backup script may run.
var backupScriptTimeout = 30 * time.Minute

// backupCheck is the longest the backup goroutine waits between checks.
var backupCheck = time.Hour

// startBackup keeps a copy of the database at path no older than interval,
// running script, if set, after each copy. It returns how often it checks and
// a function that stops it.
func startBackup(path string, interval time.Duration, script string) (time.Duration, func()) {
    var every = backupCheck
    if interval < every { every = interval }
    var next = "now"
    if info, err := os.Stat(path); err == nil && time.Since(info.ModTime()) < interval {
        next = "in ~" + roughly(interval - time.Since(info.ModTime()))
    }
    logging.Status("backing up scheduled for %s, next backup %s", path, next)
    var stop, done = make(chan struct{}), make(chan struct{})
    go func() {
        defer close(done)
        for {
            var wait = every
            if info, err := os.Stat(path); err != nil || time.Since(info.ModTime()) >= interval {
                backup(path, script, interval)
            } else if due := interval - time.Since(info.ModTime()); due < wait {
                wait = due
            }
            select {
            case <-time.After(wait):
            case <-stop:
                return
            }
        }
    }()
    return every, func() {
        close(stop)
        <-done
    }
}

// roughly renders a wait in its largest whole unit, rounded: "2h", "35m",
// "40s".
func roughly(d time.Duration) string {
    if d.Round(time.Minute) >= time.Hour { return fmt.Sprintf("%dh", d.Round(time.Hour)/time.Hour) }
    if d.Round(time.Second) >= time.Minute { return fmt.Sprintf("%dm", d.Round(time.Minute)/time.Minute) }
    return fmt.Sprintf("%ds", d.Round(time.Second)/time.Second)
}

// backup writes a consistent snapshot of the database to path with VACUUM
// INTO, through a temporary file renamed into place, then runs script through
// sh with the path as $1 and BACKUP_FILE. A script over its timeout is killed
// with its whole process group.
func backup(path, script string, interval time.Duration) {
    if db == nil { return }
    var began = time.Now()
    var tmp = path + ".tmp"
    if info, err := os.Stat(tmp); err == nil && info.Mode().IsRegular() { os.Remove(tmp) }
    var _, err = db.Exec("vacuum into ?", tmp)
    if err == nil {
        err = os.Rename(tmp, path)
    }
    if err != nil {
        os.Remove(tmp)
        logging.Err("back up database to %s: %v", path, err)
        return
    }
    var size int64
    if info, serr := os.Stat(path); serr == nil { size = info.Size() }
    var took = time.Since(began).Round(100 * time.Millisecond)
    var tookText = fmt.Sprintf("%.1fs", (took % time.Minute).Seconds())
    if took >= time.Minute { tookText = fmt.Sprintf("%dm", took/time.Minute) + tookText }
    logging.Status("database backed up to %s (%s) in %s. Next backup in %s", path, humSize(size, 0, ""), tookText, roughly(interval))
    if script == "" { return }
    var ctx, cancel = context.WithTimeout(context.Background(), backupScriptTimeout)
    defer cancel()
    var cmd = exec.CommandContext(ctx, "sh", "-c", script, "sh", path)
    cmd.Env = append(os.Environ(), "BACKUP_FILE="+path)
    cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
    cmd.Cancel = func() error {
        var err = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
        if err == syscall.ESRCH { return os.ErrProcessDone }
        return err
    }
    cmd.WaitDelay = backupScriptTimeout
    var out, runErr = cmd.CombinedOutput()
    var text = strings.TrimSpace(string(out))
    if runErr != nil {
        logging.Err("backup script: %v: %s", runErr, text)
        return
    }
    logging.Info("backup script finished: %s", text)
}

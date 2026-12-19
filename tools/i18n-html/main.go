// i18n-html checks that a page's translations have the same structure as the
// page itself. For every xxx.html in a directory it compares the tags,
// attributes and template actions with those of each xxx.<lang>.html beside
// it. The contents of <script> and <style> are ignored.
//
//	i18n-html ../telegram/
package main

import "fmt"
import "os"
import "path/filepath"
import "strings"

// translatable is the attributes whose values a reader sees, which a
// translation may change.
var translatable = map[string]bool{
    "placeholder":  true,
    "title":        true,
    "alt":          true,
    "aria-label":   true,
    "aria-placeholder": true,
}

// raw is the elements whose contents are ignored.
var raw = map[string]bool{"script": true, "style": true}

// main checks every page in the directory against its translations.
func main() {
    if len(os.Args) != 2 {
        fmt.Fprintln(os.Stderr, "usage: i18n-html <directory>")
        os.Exit(2)
    }
    var files, err = filepath.Glob(filepath.Join(os.Args[1], "*.html"))
    if err != nil {
        fmt.Fprintf(os.Stderr, "i18n-html: %v\n", err)
        os.Exit(2)
    }
    var refs = map[string]bool{}
    var trans = map[string][]string{}
    for _, f := range files {
        var base, lang = split(f)
        if lang == "" {
            refs[base] = true
        } else {
            trans[base] = append(trans[base], f)
        }
    }
    var bad = 0
    for base, list := range trans {
        if !refs[base] {
            fmt.Fprintf(os.Stderr, "%s.<lang>.html has no reference %s.html\n", base, base)
            bad++
            continue
        }
        var want, err = skeleton(base + ".html")
        if err != nil {
            fmt.Fprintf(os.Stderr, "i18n-html: %v\n", err)
            os.Exit(2)
        }
        for _, f := range list {
            var got, err = skeleton(f)
            if err != nil {
                fmt.Fprintf(os.Stderr, "i18n-html: %v\n", err)
                os.Exit(2)
            }
            if d := diff(want, got); d != "" {
                fmt.Fprintf(os.Stderr, "%s does not match %s.html:\n%s\n", f, base, d)
                bad++
                continue
            }
            fmt.Printf("%s: %s matches (%d elements)\n", filepath.Base(base)+".html", lang(f), len(want))
        }
    }
    if bad > 0 { os.Exit(1) }
}

// split is the reference a file belongs to and its language, "" for the
// reference itself.
func split(path string) (string, string) {
    var stem = strings.TrimSuffix(path, ".html")
    var dot = strings.LastIndex(stem, ".")
    if dot < 0 { return stem, "" }
    var tag = stem[dot+1:]
    if !isLang(tag) { return stem, "" }
    return stem[:dot], tag
}

// isLang reports whether s is a language tag: two lowercase letters and an
// optional region.
func isLang(s string) bool {
    var main, region, dashed = strings.Cut(s, "-")
    if len(main) != 2 || !lower(main) { return false }
    if dashed && (len(region) != 2 || !upper(region)) { return false }
    return true
}

func lower(s string) bool {
    for _, c := range s {
        if c < 'a' || c > 'z' { return false }
    }
    return true
}

func upper(s string) bool {
    for _, c := range s {
        if c < 'A' || c > 'Z' { return false }
    }
    return true
}

// lang is the language a translation file is in.
func lang(path string) string {
    var _, l = split(path)
    return l
}

// diff is the first line on which two skeletons differ.
func diff(want, got []string) string {
    for i := 0; i < len(want) || i < len(got); i++ {
        var a, b = "(end of file)", "(end of file)"
        if i < len(want) { a = want[i] }
        if i < len(got) { b = got[i] }
        if a != b {
            return fmt.Sprintf("  element %d\n    reference:   %s\n    translation: %s", i+1, a, b)
        }
    }
    return ""
}

func skeleton(path string) ([]string, error) {
    var b, err = os.ReadFile(path)
    if err != nil { return nil, err }
    return strip(string(b)), nil
}

// strip reduces a page to its structure: one line per tag and per template
// action, in order.
func strip(src string) []string {
    var out []string
    for i := 0; i < len(src); {
        if a, n := action(src, i); n > 0 {
            out = append(out, a)
            i += n
            continue
        }
        if src[i] != '<' {
            i++
            continue
        }
        if strings.HasPrefix(src[i:], "<!--") {
            var end = strings.Index(src[i:], "-->")
            if end < 0 { break }
            i += end + 3
            continue
        }
        var end = tagEnd(src, i)
        var name, norm = normalize(src[i:end])
        out = append(out, norm)
        i = end
        if raw[name] {
            var close = "</" + name
            var at = index(src[i:], close)
            if at < 0 { break }
            i += at
        }
    }
    return out
}

// index is strings.Index ignoring the case of hay.
func index(hay, needle string) int {
    return strings.Index(strings.ToLower(hay), strings.ToLower(needle))
}

// tagEnd is the offset just past the tag starting at i. A ">" in a quoted
// value or a template action does not end it.
func tagEnd(src string, i int) int {
    for j := i + 1; j < len(src); {
        if _, n := action(src, j); n > 0 {
            j += n
            continue
        }
        switch src[j] {
        case '"', '\'':
            var q = src[j]
            for j++; j < len(src) && src[j] != q; {
                if _, n := action(src, j); n > 0 {
                    j += n
                    continue
                }
                j++
            }
            j++
        case '>':
            return j + 1
        default:
            j++
        }
    }
    return len(src)
}

// action reads the template action at i, returning it and its length.
func action(src string, i int) (string, int) {
    if !strings.HasPrefix(src[i:], "{{") { return "", 0 }
    var end = strings.Index(src[i:], "}}")
    if end < 0 { return "", 0 }
    return src[i : i+end+2], end + 2
}

// normalize rewrites one tag into its comparable form, with whitespace
// collapsed and translatable values reduced to their actions. It also returns
// the element's name, "" for a doctype or a closing tag.
func normalize(tag string) (string, string) {
    var inner = strings.TrimSuffix(strings.TrimPrefix(tag, "<"), ">")
    inner = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(inner), "/"))
    if inner == "" { return "", "<>" }
    if inner[0] == '!' || inner[0] == '/' {
        return "", "<" + strings.Join(strings.Fields(inner), " ") + ">"
    }
    var pos = 0
    for pos < len(inner) && !space(inner[pos]) { pos++ }
    var name = strings.ToLower(inner[:pos])
    var parts = []string{name}
    for pos < len(inner) {
        for pos < len(inner) && space(inner[pos]) { pos++ }
        var start = pos
        for pos < len(inner) && !space(inner[pos]) && inner[pos] != '=' { pos++ }
        if pos == start { break }
        var attr = strings.ToLower(inner[start:pos])
        if pos >= len(inner) || inner[pos] != '=' {
            parts = append(parts, attr)
            continue
        }
        pos++
        var value string
        value, pos = readValue(inner, pos)
        if translatable[attr] { value = actions(value) }
        parts = append(parts, attr+`="`+value+`"`)
    }
    return name, "<" + strings.Join(parts, " ") + ">"
}

func space(c byte) bool { return c == ' ' || c == '\t' || c == '\n' || c == '\r' }

// readValue reads an attribute value at pos, without its quotes, and returns
// it with the offset past it.
func readValue(inner string, pos int) (string, int) {
    if pos < len(inner) && (inner[pos] == '"' || inner[pos] == '\'') {
        var q = inner[pos]
        var start = pos + 1
        for pos = start; pos < len(inner) && inner[pos] != q; {
            if _, n := action(inner, pos); n > 0 {
                pos += n
                continue
            }
            pos++
        }
        return inner[start:pos], pos + 1
    }
    var start = pos
    for pos < len(inner) && !space(inner[pos]) { pos++ }
    return inner[start:pos], pos
}

// actions keeps only the template actions in s.
func actions(s string) string {
    var out strings.Builder
    for i := 0; i < len(s); {
        if a, n := action(s, i); n > 0 {
            out.WriteString(a)
            i += n
            continue
        }
        i++
    }
    return out.String()
}

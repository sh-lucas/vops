package daemon

import (
	"context"
	"fmt"
	"net/http/httptest"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestJournalLongAndRawLines(t *testing.T) {
	if _, err := exec.LookPath("systemd-cat"); err != nil {
		t.Skip("no journald")
	}
	project := fmt.Sprintf("logtest%d", time.Now().UnixNano())
	long, colored := strings.Repeat("x", 6000), "\x1b[31mred\x1b[0m \xff" // journalctl's json drops the first without --all, and makes the second an array
	cat := exec.Command("systemd-cat", "-t", "vops."+project+".svc")
	cat.Stdin = strings.NewReader(long + "\n" + colored + "\n")
	if err := cat.Run(); err != nil {
		t.Skip("systemd-cat:", err)
	}
	var got []string
	for range 50 {
		rec := httptest.NewRecorder()
		if ok, _ := (&Daemon{}).journal(context.Background(), rec, project, []string{"svc"}, logQuery{N: 10}); ok {
			if got = strings.Split(strings.TrimSuffix(rec.Body.String(), "\n"), "\n"); len(got) == 2 {
				break
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	if len(got) != 2 {
		t.Skipf("journal not readable here (%d lines)", len(got))
	}
	if !strings.HasSuffix(got[0], "| "+long) || !strings.HasSuffix(got[1], "| "+colored) {
		t.Fatalf("got %d and %d bytes: %.60q %q", len(got[0]), len(got[1]), got[0], got[1])
	}
}

// watchedRecorder tells saw what the body is after each write.
type watchedRecorder struct {
	*httptest.ResponseRecorder
	saw func(body string)
}

func (w *watchedRecorder) Write(b []byte) (int, error) {
	n, err := w.ResponseRecorder.Write(b)
	w.saw(w.Body.String())
	return n, err
}

// TestJournalPaging writes lines to the real journal (skipped without one) and pages back through them.
func TestJournalPaging(t *testing.T) {
	if _, err := exec.LookPath("systemd-cat"); err != nil {
		t.Skip("no journald")
	}
	project := fmt.Sprintf("logtest%d", time.Now().UnixNano())
	cat := exec.Command("systemd-cat", "-t", "vops."+project+".svc")
	var in strings.Builder
	for i := range 25 {
		fmt.Fprintf(&in, "line %02d\n", i)
	}
	cat.Stdin = strings.NewReader(in.String())
	if err := cat.Run(); err != nil {
		t.Skip("systemd-cat:", err)
	}
	d := &Daemon{}
	get := func(q logQuery) (lines []string, before string) {
		rec := httptest.NewRecorder()
		ok, err := d.journal(context.Background(), rec, project, []string{"svc"}, q)
		if err != nil || !ok {
			return nil, ""
		}
		for l := range strings.Lines(rec.Body.String()) {
			lines = append(lines, l[strings.Index(l, "| ")+2:len(l)-1])
		}
		return lines, rec.Header().Get("X-Vops-Before")
	}
	var lines []string
	for range 50 { // journald writes asynchronously
		if lines, _ = get(logQuery{N: 100}); len(lines) == 25 {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if len(lines) != 25 {
		t.Skipf("journal not readable here (%d lines)", len(lines))
	}

	var all []string
	page, before := get(logQuery{N: 10})
	for all = page; before != ""; all = append(page, all...) {
		page, before = get(logQuery{N: 10, Before: before})
	}
	if strings.Join(all, ",") != strings.Join(lines, ",") {
		t.Fatalf("paged:\n%v\nwant:\n%v", all, lines)
	}

	pcre := journalGrep
	defer func() { journalGrep = pcre }()
	for _, native := range []bool{true, false} { // journalctl --grep, then the go filter
		journalGrep = func() bool { return native }
		found, before := get(logQuery{N: 2, Grep: "LINE 0"})
		if strings.Join(found, ",") != "line 08,line 09" || before == "" {
			t.Fatalf("grep (native %v): %v %q", native, found, before)
		}
		found, _ = get(logQuery{N: 5, Grep: "LINE 0", Before: before})
		if strings.Join(found, ",") != "line 03,line 04,line 05,line 06,line 07" {
			t.Fatalf("grep before (native %v): %v", native, found)
		}
	}

	// follow: the last lines, then new ones as they come
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	rec := &watchedRecorder{ResponseRecorder: httptest.NewRecorder(), saw: func(out string) {
		switch {
		case strings.HasSuffix(out, "late line\n"):
			cancel()
		case strings.HasSuffix(out, "line 24\n"): // the history is out: write while it follows
			late := exec.Command("systemd-cat", "-t", "vops."+project+".svc")
			late.Stdin = strings.NewReader("late line\n")
			late.Run()
		}
	}}
	d.journal(ctx, rec, project, []string{"svc"}, logQuery{N: 2, Follow: true})
	if out := rec.Body.String(); strings.Count(out, "\n") != 3 || !strings.Contains(out, "line 24") || !strings.HasSuffix(out, "| late line\n") {
		t.Fatalf("follow:\n%s", out)
	}

	// since/until: bound the window; X-Vops-First/Last describe the whole history regardless of the filter
	time.Sleep(1100 * time.Millisecond)
	cut := time.Now().Unix()
	time.Sleep(1100 * time.Millisecond)
	postLate := exec.Command("systemd-cat", "-t", "vops."+project+".svc")
	postLate.Stdin = strings.NewReader("post 00\npost 01\n")
	if err := postLate.Run(); err != nil {
		t.Skip("systemd-cat:", err)
	}
	var older, newer []string
	for range 50 {
		older, _ = get(logQuery{N: 100, Until: cut})
		newer, _ = get(logQuery{N: 100, Since: cut})
		if len(older) == 26 && len(newer) == 2 {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if strings.Join(older, ",") != strings.Join(lines, ",")+",late line" {
		t.Fatalf("until %d: %v", cut, older)
	}
	if strings.Join(newer, ",") != "post 00,post 01" {
		t.Fatalf("since %d: %v", cut, newer)
	}

	bounds := httptest.NewRecorder()
	if _, err := d.journal(context.Background(), bounds, project, []string{"svc"}, logQuery{N: 100, Since: cut}); err != nil {
		t.Fatal(err)
	}
	first, last := bounds.Header().Get("X-Vops-First"), bounds.Header().Get("X-Vops-Last")
	if first == "" || last == "" {
		t.Fatalf("first/last headers missing: %q %q", first, last)
	}
	if f, _ := strconv.ParseInt(first, 10, 64); f > cut {
		t.Fatalf("X-Vops-First %s should be before the cut %d (headers ignore since/until)", first, cut)
	}
	if l, _ := strconv.ParseInt(last, 10, 64); l < cut {
		t.Fatalf("X-Vops-Last %s should be at/after the newest line", last)
	}
}

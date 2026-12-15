// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package androidvmtest

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"image"
	"image/png"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

const (
	uiDumpPath    = "/data/local/tmp/tailscale-ui.xml"
	editTextClass = "android.widget.EditText"
)

type uiNode struct {
	Text       string   `xml:"text,attr"`
	ResourceID string   `xml:"resource-id,attr"`
	Class      string   `xml:"class,attr"`
	Package    string   `xml:"package,attr"`
	Desc       string   `xml:"content-desc,attr"`
	Checkable  bool     `xml:"checkable,attr"`
	Checked    bool     `xml:"checked,attr"`
	Clickable  bool     `xml:"clickable,attr"`
	Enabled    bool     `xml:"enabled,attr"`
	Focused    bool     `xml:"focused,attr"`
	Bounds     string   `xml:"bounds,attr"`
	Children   []uiNode `xml:"node"`
}

type uiScreen struct {
	raw   string
	nodes []uiNode
}

func parseUIDump(data string) (uiScreen, error) {
	var h struct {
		Nodes []uiNode `xml:"node"`
	}
	if err := xml.Unmarshal([]byte(data), &h); err != nil {
		return uiScreen{}, fmt.Errorf("parsing UI dump: %w", err)
	}
	s := uiScreen{raw: data}
	var walk func([]uiNode)
	walk = func(nodes []uiNode) {
		for _, n := range nodes {
			s.nodes = append(s.nodes, n)
			walk(n.Children)
		}
	}
	walk(h.Nodes)
	if len(s.nodes) == 0 {
		return uiScreen{}, errors.New("UI dump has no nodes")
	}
	return s, nil
}

// checkDumpOutput rejects a failed dump, since uiautomator then leaves the previous file in place.
func checkDumpOutput(out string) error {
	if !strings.Contains(out, "UI hierchary dumped to:") {
		return fmt.Errorf("uiautomator dump failed: %s", strings.TrimSpace(out))
	}
	return nil
}

func (s uiScreen) find(match func(uiNode) bool) (uiNode, bool) {
	for _, n := range s.nodes {
		if match(n) {
			return n, true
		}
	}
	return uiNode{}, false
}

func (s uiScreen) has(match func(uiNode) bool) bool {
	_, ok := s.find(match)
	return ok
}

func (s uiScreen) pkg() string {
	return s.nodes[0].Package
}

// row returns the innermost clickable node that holds a match, which is the row a text sits in.
func (s uiScreen) row(match func(uiNode) bool) (uiNode, bool) {
	var row uiNode
	var found bool
	for _, n := range s.nodes {
		if n.Clickable && n.holds(match) {
			row, found = n, true
		}
	}
	return row, found
}

func (n uiNode) holds(match func(uiNode) bool) bool {
	if match(n) {
		return true
	}
	return slices.ContainsFunc(n.Children, func(c uiNode) bool { return c.holds(match) })
}

func withText(text string) func(uiNode) bool {
	return func(n uiNode) bool { return n.Text == text }
}

func withDesc(desc string) func(uiNode) bool {
	return func(n uiNode) bool { return n.Desc == desc }
}

func withClass(class string) func(uiNode) bool {
	return func(n uiNode) bool { return n.Class == class }
}

func withResourceIDSuffix(suffix string) func(uiNode) bool {
	return func(n uiNode) bool { return strings.HasSuffix(n.ResourceID, suffix) }
}

func withTextFold(text string) func(uiNode) bool {
	return func(n uiNode) bool { return strings.EqualFold(n.Text, text) }
}

func withTextPrefixFold(prefix string) func(uiNode) bool {
	return func(n uiNode) bool {
		return len(n.Text) >= len(prefix) && strings.EqualFold(n.Text[:len(prefix)], prefix)
	}
}

var boundsRE = regexp.MustCompile(`^\[(\d+),(\d+)\]\[(\d+),(\d+)\]$`)

func (n uiNode) rect() (image.Rectangle, error) {
	m := boundsRE.FindStringSubmatch(n.Bounds)
	if m == nil {
		return image.Rectangle{}, fmt.Errorf("unexpected bounds %q", n.Bounds)
	}
	var v [4]int
	for i := range v {
		v[i], _ = strconv.Atoi(m[i+1])
	}
	return image.Rect(v[0], v[1], v[2], v[3]), nil
}

func (n uiNode) center() (x, y int, err error) {
	r, err := n.rect()
	if err != nil {
		return 0, 0, err
	}
	return (r.Min.X + r.Max.X) / 2, (r.Min.Y + r.Max.Y) / 2, nil
}

func dumpUI(adb adbRunner) (uiScreen, error) {
	adb.runOutputAllowError("shell", "rm", "-f", uiDumpPath)
	out, err := adb.runOutputAllowError("shell", "uiautomator", "dump", uiDumpPath)
	if err != nil {
		return uiScreen{}, fmt.Errorf("uiautomator dump: %v\n%s", err, out)
	}
	if err := checkDumpOutput(out); err != nil {
		return uiScreen{}, err
	}
	data, err := adb.runOutputAllowError("exec-out", "cat", uiDumpPath)
	if err != nil {
		return uiScreen{}, fmt.Errorf("reading UI dump: %v\n%s", err, data)
	}
	return parseUIDump(data)
}

func screenshot(adb adbRunner) (image.Image, error) {
	out, err := adb.runOutputAllowError("exec-out", "screencap", "-p")
	if err != nil {
		return nil, fmt.Errorf("adb exec-out screencap -p: %v", err)
	}
	return png.Decode(strings.NewReader(out))
}

func pollUI(t *testing.T, adb adbRunner, what string, step func(uiScreen) bool) uiScreen {
	t.Helper()
	return pollUIFor(t, adb, what, *waitTimeout, step)
}

func pollUIFor(t *testing.T, adb adbRunner, what string, timeout time.Duration, step func(uiScreen) bool) uiScreen {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var last uiScreen
	var lastErr error
	for time.Now().Before(deadline) {
		s, err := dumpUI(adb)
		if err != nil {
			lastErr = err
		} else {
			last = s
			if title, wait, ok := notResponding(s); ok {
				if strings.HasPrefix(title, appString(t, strAppName)+" ") {
					t.Fatalf("Android shows %q", title)
				}
				t.Logf("tapping %q on %q", wait.Text, title)
				tap(t, adb, wait)
			} else if step(s) {
				return s
			}
		}
		time.Sleep(500 * time.Millisecond)
	}
	logUIDiagnostics(t, adb, last, lastErr)
	t.Fatalf("timed out after %v waiting for %s", timeout, what)
	return uiScreen{}
}

func notResponding(s uiScreen) (title string, wait uiNode, ok bool) {
	wait, ok = s.find(withResourceIDSuffix(":id/aerr_wait"))
	alert, _ := s.find(withResourceIDSuffix(":id/alertTitle"))

	// Wait lets the hung launcher repeatedly interrupt taps during login.
	if ok && alert.Text == "Pixel Launcher isn't responding" {
		if closeApp, found := s.find(withResourceIDSuffix(":id/aerr_close")); found {
			return alert.Text, closeApp, true
		}
	}

	return alert.Text, wait, ok
}

func waitForNode(t *testing.T, adb adbRunner, what string, match func(uiNode) bool) uiNode {
	t.Helper()
	var found uiNode
	pollUI(t, adb, what, func(s uiScreen) bool {
		n, ok := s.find(match)
		found = n
		return ok
	})
	return found
}

func tap(t *testing.T, adb adbRunner, n uiNode) {
	t.Helper()
	x, y, err := n.center()
	if err != nil {
		t.Fatal(err)
	}
	adb.shell(t, "input", "tap", strconv.Itoa(x), strconv.Itoa(y))
}

func swipeUp(t *testing.T, adb adbRunner) {
	t.Helper()
	out := adb.shellOutput(t, "wm", "size")
	var w, h int
	if _, err := fmt.Sscanf(strings.TrimSpace(out[strings.LastIndex(out, ":")+1:]), "%dx%d", &w, &h); err != nil {
		t.Fatalf("parsing wm size %q: %v", out, err)
	}
	adb.shell(t, "input", "swipe", strconv.Itoa(w/2), strconv.Itoa(h*3/4), strconv.Itoa(w/2), strconv.Itoa(h/4))
}

func typeInto(t *testing.T, adb adbRunner, field uiNode, text string) {
	t.Helper()
	tap(t, adb, field)
	waitForNode(t, adb, "a focused text field", func(n uiNode) bool { return n.Class == editTextClass && n.Focused })
	adb.shell(t, "input", "text", text)
	waitForNode(t, adb, fmt.Sprintf("a text field showing %q", text), func(n uiNode) bool { return n.Class == editTextClass && n.Text == text })
}

// hideKeyboard presses BACK only while the keyboard shows, since BACK also closes a dialog.
func hideKeyboard(t *testing.T, adb adbRunner) {
	t.Helper()
	shown := func() bool {
		return strings.Contains(adb.shellOutput(t, "dumpsys", "input_method"), "mInputShown=true")
	}
	if !shown() {
		return
	}
	adb.shell(t, "input", "keyevent", "KEYCODE_BACK")
	for deadline := time.Now().Add(*waitTimeout); shown(); time.Sleep(500 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the soft keyboard still shows after BACK")
		}
	}
}

func prepareDeviceForUI(t *testing.T, adb adbRunner) {
	t.Helper()
	adb.shell(t, "svc", "power", "stayon", "true")
	adb.shell(t, "input", "keyevent", "KEYCODE_WAKEUP")
	adb.shell(t, "wm", "dismiss-keyguard")
	for _, setting := range []string{"window_animation_scale", "transition_animation_scale", "animator_duration_scale"} {
		adb.shell(t, "settings", "put", "global", setting, "0")
	}
}

// keepAllRecordings also keeps the videos of passing cases, for use on a dev branch only.
const keepAllRecordings = false

func recordScreen(t *testing.T, adb adbRunner) {
	t.Helper()
	const remote = "/data/local/tmp/tailscale-screen.mp4"
	adb.runOutputAllowError("shell", "rm", "-f", remote)
	// t.Context ends before cleanups run, so the recorder gets its own deadline to finish the file.
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	var out bytes.Buffer
	rec := exec.CommandContext(ctx, adb.path, adb.args("shell", "screenrecord", "--size", "720x1280", "--bit-rate", "2000000", remote)...)
	rec.Stdout, rec.Stderr = &out, &out
	if err := rec.Start(); err != nil {
		cancel()
		t.Logf("screenrecord did not start: %v", err)
		return
	}
	t.Cleanup(func() {
		defer cancel()
		adb.runOutputAllowError("shell", "pkill", "-INT", "screenrecord")
		timer := time.AfterFunc(15*time.Second, cancel)
		err := rec.Wait()
		timer.Stop()
		if !t.Failed() && !keepAllRecordings {
			return
		}
		if err != nil {
			t.Logf("screenrecord: %v\n%s", err, out.Bytes())
		}
		if pulled, err := adb.runOutputAllowError("pull", remote, filepath.Join(t.ArtifactDir(), "screen.mp4")); err != nil {
			t.Logf("adb pull %s: %v\n%s", remote, err, pulled)
		}
	})
}

func logUIDiagnostics(t *testing.T, adb adbRunner, last uiScreen, lastErr error) {
	t.Helper()
	if lastErr != nil {
		t.Logf("last UI dump error: %v", lastErr)
	}
	if len(last.nodes) > 0 {
		var visible []string
		for _, n := range last.nodes {
			if n.Text != "" {
				visible = append(visible, fmt.Sprintf("text=%q", n.Text))
			}
			if n.Desc != "" {
				visible = append(visible, fmt.Sprintf("desc=%q", n.Desc))
			}
		}
		t.Logf("last screen (package %s): %s\n%s", last.pkg(), strings.Join(visible, " "), last.raw)
	}
	for _, args := range [][]string{
		{"logcat", "-d", "-t", "500"},
		{"logcat", "-d", "-b", "crash"},
		{"logcat", "-d", "-b", "system", "-s", "ActivityTaskManager"},
		{"shell", "dumpsys activity activities | grep -E 'ResumedActivity'"},
	} {
		out, err := adb.runOutputAllowError(args...)
		t.Logf("adb %v (err=%v):\n%s", args, err, out)
	}
}

const sampleUIDump = `<?xml version='1.0' encoding='UTF-8' standalone='yes' ?><hierarchy rotation="0"><node index="0" text="" resource-id="" class="android.widget.FrameLayout" package="com.example.test" content-desc="" checkable="false" checked="false" focused="false" bounds="[0,0][1080,2400]"><node index="0" text="Title" resource-id="" class="android.widget.TextView" package="com.example.test" content-desc="" checkable="false" checked="false" focused="false" bounds="[84,876][996,953]" /><node index="1" text="" resource-id="" class="android.widget.EditText" package="com.example.test" content-desc="Field" checkable="false" checked="false" focused="true" bounds="[84,1000][996,1100]" /><node index="2" text="" resource-id="" class="android.widget.Switch" package="com.example.test" content-desc="" checkable="true" checked="true" focused="false" bounds="[84,1200][300,1300]"><node index="0" text="On" resource-id="" class="android.widget.TextView" package="com.example.test" content-desc="" checkable="false" checked="false" focused="false" bounds="[100,1220][200,1280]" /></node><node index="3" text="OK" resource-id="com.example.test:id/ok" class="android.widget.Button" package="com.example.test" content-desc="" checkable="false" checked="false" focused="false" bounds="[780,1404][954,1530]" /></node></hierarchy>`

func TestParseUIDump(t *testing.T) {
	s, err := parseUIDump(sampleUIDump)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := len(s.nodes), 6; got != want {
		t.Fatalf("got %d nodes; want %d", got, want)
	}
	if got, want := s.pkg(), "com.example.test"; got != want {
		t.Errorf("pkg = %q; want %q", got, want)
	}

	ok, found := s.find(withResourceIDSuffix(":id/ok"))
	if !found || ok.Text != "OK" {
		t.Errorf("ok button = %+v, found=%v; want text OK", ok, found)
	}
	x, y, err := ok.center()
	if err != nil || x != 867 || y != 1467 {
		t.Errorf("ok button center = (%d, %d, %v); want (867, 1467, nil)", x, y, err)
	}
	if field, found := s.find(withClass(editTextClass)); !found || !field.Focused || field.Desc != "Field" {
		t.Errorf("EditText = %+v, found=%v; want focused with desc Field", field, found)
	}
	if !s.has(func(n uiNode) bool { return n.Checkable && n.Checked }) {
		t.Errorf("missing the checked switch")
	}
	if !s.has(withText("On")) {
		t.Errorf("missing a nested node")
	}
	if !s.has(withText("Title")) || !s.has(withDesc("Field")) {
		t.Errorf("missing Title text or Field desc")
	}
	if s.has(withText("missing")) {
		t.Errorf("found a node that is not in the dump")
	}

	if _, _, err := (uiNode{Bounds: "[1,2][3]"}).center(); err == nil {
		t.Errorf("center accepted malformed bounds")
	}
	if _, err := parseUIDump(`<hierarchy rotation="0"></hierarchy>`); err == nil {
		t.Errorf("parseUIDump accepted a dump with no nodes")
	}
	if _, err := parseUIDump("not xml"); err == nil {
		t.Errorf("parseUIDump accepted invalid XML")
	}

	if err := checkDumpOutput("UI hierchary dumped to: " + uiDumpPath + "\n"); err != nil {
		t.Errorf("checkDumpOutput rejected a successful dump: %v", err)
	}
	for _, out := range []string{"ERROR: could not get idle state.\n", "ERROR: null root node returned by UiTestAutomationBridge.\n"} {
		if err := checkDumpOutput(out); err == nil {
			t.Errorf("checkDumpOutput accepted %q", out)
		}
	}
}

func TestUIRow(t *testing.T) {
	const dump = `<hierarchy rotation="0"><node clickable="true" package="com.tailscale.ipn" bounds="[0,0][1080,2400]"><node clickable="true" bounds="[42,300][1038,470]"><node text="EXIT NODE" bounds="[84,320][300,350]" /><node text="%s" bounds="[84,360][400,410]" /></node><node clickable="true" bounds="[0,600][1080,700]"><node text="tsnetpeer" bounds="[84,620][400,680]" /></node></node></hierarchy>`
	for _, headline := range []string{"None", "tsnetpeer"} {
		s, err := parseUIDump(fmt.Sprintf(dump, headline))
		if err != nil {
			t.Fatal(err)
		}
		row, found := s.row(withText("EXIT NODE"))
		if !found || row.Bounds != "[42,300][1038,470]" {
			t.Fatalf("row bounds = %q, found=%v; want [42,300][1038,470]", row.Bounds, found)
		}
		if got, want := row.holds(withText("tsnetpeer")), headline == "tsnetpeer"; got != want {
			t.Errorf("with headline %q, the row holds tsnetpeer = %v; want %v", headline, got, want)
		}
	}
	if _, found := (uiScreen{nodes: []uiNode{{Text: "EXIT NODE"}}}).row(withText("EXIT NODE")); found {
		t.Errorf("row found a row with no clickable node")
	}
}

func TestNotResponding(t *testing.T) {
	const dump = `<hierarchy rotation="0"><node package="android" bounds="[0,0][1080,1920]"><node text="Pixel Launcher isn't responding" resource-id="android:id/alertTitle" bounds="[133,796][947,859]" /><node text="Close app" resource-id="android:id/aerr_close" clickable="true" bounds="[70,898][1010,1024]" /><node text="Wait" resource-id="android:id/aerr_wait" clickable="true" bounds="[70,1024][1010,1150]" /></node></hierarchy>`
	s, err := parseUIDump(dump)
	if err != nil {
		t.Fatal(err)
	}
	if title, wait, ok := notResponding(s); !ok || title != "Pixel Launcher isn't responding" || wait.Text != "Close app" {
		t.Errorf("notResponding = %q, %+v, %v; want the Pixel Launcher title and the Wait button", title, wait, ok)
	}
	normal, err := parseUIDump(sampleUIDump)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, ok := notResponding(normal); ok {
		t.Errorf("notResponding found a dialog on a normal screen")
	}
}

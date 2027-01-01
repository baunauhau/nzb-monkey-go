package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

func registerProtocol() {

	// Only works when running from inside the distributed NZBMonkeyGo.app bundle.
	// Expected layout: NZBMonkeyGo.app/Contents/MacOS/nzb-monkey-go
	macosDir := filepath.Dir(appExec)
	contentsDir := filepath.Dir(macosDir)
	appBundle := filepath.Dir(contentsDir)

	plistPath := filepath.Join(contentsDir, "Info.plist")
	if filepath.Base(macosDir) != "MacOS" {
		exitWithError()
		return
	}
	if _, err := os.Stat(plistPath); err != nil {
		if os.IsNotExist(err) {
			exitWithError()
			return
		}
		Log.Error("Unable to access '%s': %s", plistPath, err.Error())
		Log.Error("Unable to register 'nzblnk' URL protocol")
		exit(1)
		return
	}

	lsregister := "/System/Library/Frameworks/CoreServices.framework/Frameworks/LaunchServices.framework/Support/lsregister"
	cmd := exec.Command(lsregister, "-f", appBundle)
	if out, err := cmd.CombinedOutput(); err != nil {
		Log.Error("lsregister failed: %s\n%s", err.Error(), string(out))
		Log.Error("Unable to register 'nzblnk' URL protocol")
		exit(1)
	}

	// lsregister only makes the app known: another app that is the default for the links
	// stays it
	if err := becomeDefault(appBundle); err != nil {
		Log.Error("%s", err.Error())
		Log.Error("The app is registered, but 'nzblnk' links do not open with it")
		exit(1)
	}

	Log.Succ("URL protocol 'nzblnk' successfully registered to '%s'", appExec)
	if strings.Contains(appBundle, "/Downloads/") {
		Log.Warn("The app is still in the Downloads folder. If you move it, run --register again")
	}
	exit(0)
}

// becomeDefault makes macOS open the links with the app bundle and checks that it does.
func becomeDefault(bundle string) error {
	id, err := exec.Command("plutil", "-extract", "CFBundleIdentifier", "raw", "-o", "-",
		filepath.Join(bundle, "Contents", "Info.plist")).Output()
	if err != nil {
		return fmt.Errorf("unable to read the identifier of '%s': %w", bundle, err)
	}
	before := defaultHandler()
	out, err := jxa(fmt.Sprintf(`ObjC.import("CoreServices");
$.LSSetDefaultHandlerForURLScheme($("nzblnk"), $(%q))`, strings.TrimSpace(string(id))))
	if err != nil {
		return fmt.Errorf("unable to set the default app: %w", err)
	}
	if out != "0" && out != "" {
		return fmt.Errorf("macOS refused to change the default app (status %s)", out)
	}
	// macOS takes a moment
	now := defaultHandler()
	for i := 0; i < 15 && !sameFile(now, bundle); i++ {
		time.Sleep(200 * time.Millisecond)
		now = defaultHandler()
	}
	if !sameFile(now, bundle) {
		return fmt.Errorf("macOS still opens the links with '%s'", now)
	}
	if before != "" && !sameFile(before, bundle) {
		Log.Info("The links were opened by '%s' before", before)
	}
	return nil
}

// defaultHandler is the app macOS opens the links with ("" if there is none).
func defaultHandler() string {
	out, err := jxa(`ObjC.import("AppKit");
var u = $.NSWorkspace.sharedWorkspace.URLForApplicationToOpenURL($.NSURL.URLWithString("nzblnk:?h=x"));
u.isNil() ? "" : u.path.js`)
	if err != nil {
		return ""
	}
	return out
}

func jxa(script string) (string, error) {
	out, err := exec.Command("osascript", "-l", "JavaScript", "-e", script).CombinedOutput()
	text := strings.TrimSpace(string(out))
	if err != nil {
		return "", fmt.Errorf("osascript: %w %s", err, text)
	}
	return text, nil
}

// sameFile: both paths lead to the same app (/tmp is a link to /private/tmp).
func sameFile(a, b string) bool {
	x, err := os.Stat(a)
	if err != nil {
		return false
	}
	y, err := os.Stat(b)
	return err == nil && os.SameFile(x, y)
}

func exitWithError() {
	Log.Warn("'--register' requires NZBMonkeyGo.app from the release file ending in '.app.zip'")
	Log.Warn("(the plain '.zip' holds only this command-line tool).")
	Log.Warn("Download, unzip, and place NZBMonkeyGo.app in /Applications or ~/Applications,")
	Log.Warn("then run: NZBMonkeyGo.app/Contents/MacOS/nzb-monkey-go --register")
	Log.Error("Unable to register 'nzblnk' URL protocol")
	exit(1)
}

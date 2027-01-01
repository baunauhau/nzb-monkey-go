package main

// SABnzbd has two keys: the API Key (full access) and the NZB Key (adds downloads only).
// Older configurations have one setting for either, nzbkey. Now each has its own, named as
// in SABnzbd, and an API Key found in nzbkey is moved to apikey once.

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"gopkg.in/ini.v1"
)

// key is what requests are sent with: the API Key if there is one.
func (s *SABnzbd) key() string {
	if s.Apikey != "" {
		return s.Apikey
	}
	return s.Nzbkey
}

// sabnzbdKeyKind asks SABnzbd which of its keys this is: "apikey", "nzbkey", "badkey", or
// "" if it does not say.
func sabnzbdKeyKind(key string) string {
	var answer struct {
		Auth string `json:"auth"`
	}
	if err := sabnzbdCall(&answer, url.Values{"mode": {"auth"}, "key": {key}}); err != nil {
		Log.Debug("SABnzbd does not tell which key is set: %v", err)
		return ""
	}
	return answer.Auth
}

// warnSabnzbdKey says so if the key SABnzbd gets is not its API Key. It reports whether it did.
func warnSabnzbdKey() bool {
	setting := "apikey"
	if conf.Sabnzbd.Apikey == "" {
		setting = "nzbkey"
	}
	switch sabnzbdKeyKind(conf.Sabnzbd.key()) {
	case "nzbkey":
		Log.Warn("Only SABnzbd's NZB Key is set (setting %s): adding downloads works, pausing SABnzbd and choosing a category do not", setting)
	case "badkey":
		Log.Warn("SABnzbd does not know the key in the setting %s: adding downloads will fail", setting)
	default:
		return false
	}
	Log.Warn("Enter SABnzbd's API Key in the setting apikey (in SABnzbd: Config > General > API Key)")
	return true
}

// migrateSabnzbdKey moves an API Key from the setting nzbkey to apikey, in the
// configuration file as well. Without an answer from SABnzbd nothing changes: the key is
// used as before and the next start tries again.
func migrateSabnzbdKey() {
	s := &conf.Sabnzbd
	if s.Apikey != "" || s.Nzbkey == "" || !args.Serve && !slices.Contains(conf.General.Targets, "SABNZBD") {
		return
	}
	if sabnzbdKeyKind(s.Nzbkey) != "apikey" {
		return // the NZB Key belongs there
	}
	s.Apikey = s.Nzbkey
	// the real NZB Key takes its place, so that older versions using the same file can
	// still add downloads
	var answer struct {
		Config struct {
			Misc struct {
				NzbKey string `json:"nzb_key"`
			} `json:"misc"`
		} `json:"config"`
	}
	err := sabnzbdCall(&answer, url.Values{"mode": {"get_config"}, "section": {"misc"}, "keyword": {"nzb_key"}})
	if err != nil || answer.Config.Misc.NzbKey == "" {
		Log.Debug("SABnzbd does not tell its NZB Key: %v", err)
	}
	s.Nzbkey = answer.Config.Misc.NzbKey

	backup, err := rewriteConfig(confFile, func(text string) (string, error) {
		return withSabnzbdKeys(text, s.Apikey, s.Nzbkey)
	})
	if err != nil {
		Log.Warn("The setting nzbkey holds SABnzbd's API Key. It belongs in the setting apikey, but the configuration file could not be changed: %v", err)
		return
	}
	Log.Info("Configuration updated: SABnzbd's API Key moved from the setting nzbkey to apikey (old file: %s)", backup)
}

const sabnzbdKeyComments = `# SABnzbd's two keys, named as in SABnzbd (Config > General). Enter the API Key.
# API Key: full access - add downloads, pause while searching, choose a category`

const sabnzbdNzbkeyComment = `# NZB Key: can only add downloads. Used if there is no API Key`

var (
	reIniSection = regexp.MustCompile(`^\s*\[([^\]]*)\]`)
	reIniKey     = regexp.MustCompile(`^\s*([A-Za-z_]+)\s*[=:]`)
	reSabnzbdKey = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
	// the comments earlier versions wrote above nzbkey
	reOldKeyComment = regexp.MustCompile(`^\s*#\s*(NZB Key\s*$|NZB Key\. If GENERAL|Key for SABnzbd: enter the API KEY|In SABnzbd both are found in Config|  API Key = full access|  NZB Key = can only add)`)
)

// withSabnzbdKeys returns the configuration text with both keys set in [SABNZBD]; every
// other line stays as it is.
func withSabnzbdKeys(text, apikey, nzbkey string) (string, error) {
	if !reSabnzbdKey.MatchString(apikey) || nzbkey != "" && !reSabnzbdKey.MatchString(nzbkey) {
		return "", errors.New("unexpected characters in the key")
	}
	lines := strings.Split(text, "\n") // a "\r" stays at the end of its line
	section, apiLine, nzbLine := "", -1, -1
	for i, l := range lines {
		if m := reIniSection.FindStringSubmatch(l); m != nil {
			section = strings.TrimSpace(m[1])
			continue
		}
		m := reIniKey.FindStringSubmatch(l)
		if section != "SABNZBD" || m == nil {
			continue
		}
		switch m[1] {
		case "apikey":
			if apiLine >= 0 {
				return "", errors.New("apikey is set twice")
			}
			apiLine = i
		case "nzbkey":
			if nzbLine >= 0 {
				return "", errors.New("nzbkey is set twice")
			}
			nzbLine = i
		}
	}
	if nzbLine < 0 {
		return "", errors.New("the setting nzbkey was not found")
	}
	cr := ""
	if strings.HasSuffix(lines[nzbLine], "\r") {
		cr = "\r"
	}
	lines[nzbLine] = fmt.Sprintf("nzbkey = %q", nzbkey) + cr
	if apiLine >= 0 {
		lines[apiLine] = fmt.Sprintf("apikey = %q", apikey) + cr
	} else {
		from := nzbLine
		for from > 0 && reOldKeyComment.MatchString(lines[from-1]) {
			from--
		}
		block := append(strings.Split(sabnzbdKeyComments, "\n"), fmt.Sprintf("apikey = %q", apikey), sabnzbdNzbkeyComment)
		for i := range block {
			block[i] += cr
		}
		lines = slices.Replace(lines, from, nzbLine, block...)
	}
	return strings.Join(lines, "\n"), nil
}

// rewriteConfig changes the configuration file and returns the name of the copy it keeps
// of the old one. The new file replaces the old one only when it is written completely and
// differs in the keys of SABnzbd alone.
func rewriteConfig(path string, change func(string) (string, error)) (string, error) {
	path, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	old, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	text, err := change(string(old))
	if err != nil {
		return "", err
	}
	if err := sameExceptSabnzbdKeys(old, []byte(text)); err != nil {
		return "", err
	}
	// both files hold credentials: never more readable than the old one
	write := func(name string, data []byte) error {
		f, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, info.Mode().Perm()&0600)
		if err != nil {
			return err
		}
		_, err = f.Write(data)
		if err == nil {
			err = f.Sync()
		}
		return errors.Join(err, f.Close())
	}
	backup := path + ".old"
	for n := 2; ; n++ {
		err := write(backup, old)
		if err == nil {
			break
		}
		if !errors.Is(err, os.ErrExist) || n > 99 {
			return "", err
		}
		backup = fmt.Sprintf("%s.old%d", path, n)
	}
	fresh := fmt.Sprintf("%s.new%d", path, os.Getpid())
	err = write(fresh, []byte(text))
	if err == nil {
		err = os.Chmod(fresh, info.Mode().Perm())
	}
	if err == nil {
		err = os.Rename(fresh, path)
	}
	if err != nil {
		os.Remove(fresh)
		os.Remove(backup)
		return "", err
	}
	return backup, nil
}

// sameExceptSabnzbdKeys compares what the program reads from two configuration texts.
func sameExceptSabnzbdKeys(a, b []byte) error {
	read := func(data []byte) (map[string]string, error) {
		f, err := ini.LoadSources(ini.LoadOptions{IgnoreInlineComment: true}, data)
		if err != nil {
			return nil, err
		}
		out := map[string]string{}
		for _, s := range f.Sections() {
			for _, k := range s.Keys() {
				if s.Name() != "SABNZBD" || k.Name() != "apikey" && k.Name() != "nzbkey" {
					out[s.Name()+"\x00"+k.Name()] = k.Value()
				}
			}
		}
		return out, nil
	}
	x, err := read(a)
	if err != nil {
		return err
	}
	y, err := read(b)
	if err != nil {
		return err
	}
	if len(x) != len(y) {
		return errors.New("other settings would change")
	}
	for k, v := range x {
		if w, ok := y[k]; !ok || v != w {
			return errors.New("other settings would change")
		}
	}
	return nil
}

package browser

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// Run-side variables. REIN_CHROME is the binary itself, for anything that
// takes a path; CHROME_PATH and PUPPETEER_EXECUTABLE_PATH are what
// chrome-launcher (Lighthouse) and Puppeteer read, so they find it without
// being told. A library that launches Chrome itself passes its own profile and
// flags; a person or an agent launching it by hand uses `chrome`.
const (
	EnvChrome    = "REIN_CHROME"
	EnvChromeDir = "REIN_CHROME_DIR"
)

// RunEnv is what a run gets for c: the variables above, and PATH with the
// wrapper's directory in front. path is the PATH the run would otherwise get.
// Nil when runs get no Chrome.
func (c Chrome) RunEnv(wrapperDir, path string) map[string]string {
	if !c.OK() {
		return nil
	}
	p := wrapperDir
	if path != "" {
		p += string(os.PathListSeparator) + path
	}
	return map[string]string{
		EnvChrome:                   c.Path,
		EnvChromeDir:                wrapperDir,
		"CHROME_PATH":               c.Path,
		"PUPPETEER_EXECUTABLE_PATH": c.Path,
		"PATH":                      p,
	}
}

// WriteWrapper writes the `chrome` command into dir (the run's own directory,
// outside its worktree, removed when the run ends) and returns its path. Every
// launch through it gets [Flags] and a new --user-data-dir under profiles, so
// no two launches share a profile and none is the person's own.
//
// dir goes first on the run's PATH, so it must be a folder no build's write
// sandbox can write (Rein's <temp>/rein-*): a build that could plant a `git`
// there would have it run by every other run. profiles is a second folder,
// which a sandboxed Chrome must be able to write.
func WriteWrapper(dir, profiles string, c Chrome) (string, error) {
	for _, d := range []string{dir, profiles} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return "", err
		}
	}
	if runtime.GOOS == "windows" {
		p := filepath.Join(dir, "chrome.cmd")
		return p, os.WriteFile(p, []byte(windowsWrapper(profiles, c.Path)), 0o700)
	}
	p := filepath.Join(dir, "chrome")
	return p, os.WriteFile(p, []byte(unixWrapper(profiles, c.Path)), 0o700)
}

func unixWrapper(profiles, exe string) string {
	return "#!/bin/sh\n" +
		"# Written by Rein for one run. A fresh profile per launch, never a window,\n" +
		"# never the person's own profile. See rein docs/service.md.\n" +
		"profile=$(mktemp -d " + shQuote(profiles+"/profile.XXXXXX") + ") || exit 1\n" +
		// Inside any macOS sandbox (a build's write sandbox, an agent's own
		// Seatbelt) Chrome cannot start its own: macOS takes no sandbox
		// inside another, and every Chrome helper dies. Whenever a trial
		// sandbox fails, Chrome runs without its own, held only by the one
		// it is already in.
		"nosandbox=\n" +
		"if [ -x /usr/bin/sandbox-exec ] && ! /usr/bin/sandbox-exec -p '(version 1)(allow default)' /usr/bin/true 2>/dev/null; then nosandbox=--no-sandbox; fi\n" +
		"exec " + shQuote(exe) + " " + strings.Join(Flags, " ") + " $nosandbox --user-data-dir=\"$profile\" \"$@\"\n"
}

func windowsWrapper(profiles, exe string) string {
	return "@echo off\r\n" +
		"rem Written by Rein for one run. A fresh profile per launch, never a window,\r\n" +
		"rem never the person's own profile. See rein docs/service.md.\r\n" +
		"setlocal\r\n" +
		"set \"REIN_PROFILE=" + profiles + "\\profile-%RANDOM%%RANDOM%%RANDOM%\"\r\n" +
		"mkdir \"%REIN_PROFILE%\" || exit /b 1\r\n" +
		"\"" + exe + "\" " + strings.Join(Flags, " ") + " --user-data-dir=\"%REIN_PROFILE%\" %*\r\n"
}

// shQuote single-quotes s for sh.
func shQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

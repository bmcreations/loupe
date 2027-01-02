//go:build darwin && arm64

package iosapp

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
)

// The gates run a real app, one of them without the clipboard rule. So they run
// only through "make headless-ios-gates", and only the fixture, which each run
// builds from the sources here. They take no finished build.
const gatesEnv = "LOUPE_IOSAPP_GATES"

const (
	fixtureID      = "dev.bmcreations.loupe.headlessfixture"
	fixtureSources = "../../../tools/iosapp/fixture"
)

// auditedSources is the digest of the fixture's sources. Read them again before
// you change it: with the clipboard rule off, nothing but their own care keeps
// them from the user's clipboard.
const auditedSources = "9b5839b2d51dc3500da31ecf7d374ad03277cb7bd8b86af639f5d6a9339e401a"

// What a source must not have: the general pasteboard, UIKit's copy, cut and
// paste, which use the host's clipboard even when its service is denied, and
// steps that would run a program or bring in other code during the build.
var (
	unsafeCode  = regexp.MustCompile(`(?i)(UI|NS)Pasteboard\s*\.\s*(general|withUniqueName)|generalPasteboard|\.\s*(copy|cut|paste)\s*\(|#selector\(\s*(\w+\.)*(copy|cut|paste)\b|NSSelectorFromString|PasteButton|UIPasteControl`)
	unsafeBuild = regexp.MustCompile(`(?im)^\s*-?\s*\w*(scripts?|command|packages?|include|plugins|schemes|projectReferences|buildRules|attributes)\s*:`)
)

// digest covers the path, kind and content of everything in dir but the Xcode
// project, which is made from the rest.
func digest(dir string) (string, error) {
	sum := sha256.New()
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name, _ := filepath.Rel(dir, path)
		switch {
		case d.IsDir() && filepath.Ext(name) == ".xcodeproj":
			return fs.SkipDir
		case d.IsDir():
			return nil
		case !d.Type().IsRegular():
			return fmt.Errorf("%s is not a file", name)
		}
		b, err := os.ReadFile(path)
		fmt.Fprintf(sum, "%q %d\n", name, len(b))
		sum.Write(b)
		return err
	})
	return hex.EncodeToString(sum.Sum(nil)), err
}

// auditSources fails unless dir holds the sources that were read for this gate.
func auditSources(dir string) error {
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		} else if filepath.Ext(path) == ".xcodeproj" {
			return fs.SkipDir
		}
		unsafe := unsafeCode
		switch filepath.Ext(path) {
		case ".yml":
			unsafe = unsafeBuild
		case ".swift", ".c", ".h":
		default:
			return nil
		}
		b, err := os.ReadFile(path)
		if found := unsafe.Find(b); err == nil && found != nil {
			return fmt.Errorf("%s has %q: the fixture must use disposable named pasteboards only, and build nothing else", path, found)
		}
		return err
	})
	if err != nil {
		return err
	}
	if got, err := digest(dir); err != nil || got != auditedSources {
		return fmt.Errorf("the fixture's sources are not the audited ones: %s, %v", got, err)
	}
	return nil
}

// fixtureBuild is one build, with the copy of the sources it was made from.
type fixtureBuild struct{ sources, app, digest string }

// check fails when the sources or the app are not those of the build, or the app
// is another.
func (f fixtureBuild) check() error {
	if err := auditSources(f.sources); err != nil {
		return err
	}
	if got, err := digest(f.app); err != nil || got != f.digest {
		return fmt.Errorf("the fixture changed after it was built: %v", err)
	}
	return checkID(f.app)
}

func checkID(app string) error {
	id, err := exec.Command("/usr/libexec/PlistBuddy", "-c", "Print :CFBundleIdentifier", filepath.Join(app, "Info.plist")).Output()
	if err != nil || strings.TrimSpace(string(id)) != fixtureID {
		return fmt.Errorf("the app is %q, not the fixture: %v", id, err)
	}
	return nil
}

// preparedCopy is what Prepare made of a build, and what a gate runs: its
// folder, its program and the digest of all its files.
type preparedCopy struct {
	app             Prepared
	folder, program os.FileInfo
	digest          string
}

func seal(app Prepared) (c preparedCopy, err error) {
	c.app = app
	if c.folder, err = os.Lstat(app.App); err != nil {
		return c, err
	}
	if c.program, err = os.Lstat(app.Executable); err != nil {
		return c, err
	}
	if c.digest, err = digest(app.App); err != nil {
		return c, err
	}
	return c, c.check()
}

// check fails when the copy is another, holds something else, or is not the
// fixture's.
func (c preparedCopy) check() error {
	folder, err := os.Lstat(c.app.App)
	if err != nil || !folder.IsDir() || !os.SameFile(folder, c.folder) {
		return fmt.Errorf("%s is not the folder that was prepared: %v", c.app.App, err)
	}
	program, err := os.Lstat(c.app.Executable)
	if err != nil || !program.Mode().IsRegular() || !os.SameFile(program, c.program) {
		return fmt.Errorf("%s is not the program that was prepared: %v", c.app.Executable, err)
	}
	if got, err := digest(c.app.App); err != nil || got != c.digest {
		return fmt.Errorf("the copy changed after it was prepared: %v", err)
	}
	return checkID(c.app.App)
}

// freshFixture builds the fixture once per run, in the run's own home folder.
var freshFixture = sync.OnceValues(func() (fixtureBuild, error) {
	dir, err := os.MkdirTemp(os.Getenv("HOME"), "fixture-")
	if err != nil {
		return fixtureBuild{}, err
	}
	f := fixtureBuild{sources: filepath.Join(dir, "sources"), app: filepath.Join(dir, "build/Build/Products/Debug-iphoneos/HeadlessFixture.app")}
	if err := os.CopyFS(f.sources, os.DirFS(fixtureSources)); err != nil {
		return f, err
	}
	// A project left in the checkout is not one of the sources.
	project := filepath.Join(f.sources, "HeadlessFixture.xcodeproj")
	if err := os.RemoveAll(project); err != nil {
		return f, err
	}
	if err := auditSources(f.sources); err != nil {
		return f, err
	}
	for _, args := range [][]string{
		{"xcodegen", "generate", "--quiet"},
		{"xcodebuild", "build", "-project", project, "-scheme", "HeadlessFixture", "-destination", "generic/platform=iOS",
			"-derivedDataPath", filepath.Join(dir, "build"), "CODE_SIGNING_ALLOWED=NO", "-quiet"},
	} {
		cmd := exec.Command(args[0], args[1:]...)
		cmd.Dir, cmd.Env = f.sources, append(os.Environ(), "HOME="+userHome)
		if out, err := cmd.CombinedOutput(); err != nil {
			return f, fmt.Errorf("%s: %v: %s", args[0], err, out)
		}
	}
	if f.digest, err = digest(f.app); err != nil {
		return f, err
	}
	return f, f.check()
})

// theFixture returns this run's build, once it has made sure that it still is.
func theFixture(t *testing.T) fixtureBuild {
	t.Helper()
	if os.Getenv(gatesEnv) == "" {
		t.Skip("run make headless-ios-gates")
	}
	f, err := freshFixture()
	if err == nil {
		err = f.check()
	}
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func TestFixtureAudit(t *testing.T) {
	if err := auditSources(fixtureSources); err != nil {
		t.Fatal(err)
	}
	for name, add := range map[string]string{
		"Sources/More.swift":      "let board = UIPasteboard\n    .general",
		"Sources/Edit.swift":      "field.paste(nil)",
		"Sources/Harmless.swift":  "let more = 1",
		"LoadProbe/LoadProbe.c":   "int more;",
		"Sources/Assets/more.bin": "x",
		"project.yml":             "targets:\n  HeadlessFixture:\n    preBuildScripts: [{ script: x }]\n",
	} {
		dir := filepath.Join(t.TempDir(), "fixture")
		if err := os.CopyFS(dir, os.DirFS(fixtureSources)); err != nil {
			t.Fatal(err)
		}
		write(t, filepath.Join(dir, name), add)
		if auditSources(dir) == nil {
			t.Errorf("accepted sources with %s changed", name)
		}
	}
}

func TestFixtureBuildIsBound(t *testing.T) {
	info := func(id string) string { return strings.Replace(testPlist, "dev.example.app", id, 1) }
	for name, change := range map[string]func(f *fixtureBuild){
		"":                  func(*fixtureBuild) {},
		"a changed program": func(f *fixtureBuild) { write(t, filepath.Join(f.app, "program"), "other") },
		"a file more":       func(f *fixtureBuild) { write(t, filepath.Join(f.app, "Frameworks/More.dylib"), "x") },
		"other sources":     func(f *fixtureBuild) { write(t, filepath.Join(f.sources, "Sources/More.swift"), "") },
		"another app": func(f *fixtureBuild) {
			write(t, filepath.Join(f.app, "Info.plist"), info("dev.example.app"))
			f.digest, _ = digest(f.app)
		},
	} {
		f := fixtureBuild{sources: filepath.Join(t.TempDir(), "sources"), app: filepath.Join(t.TempDir(), "Small.app")}
		if err := os.CopyFS(f.sources, os.DirFS(fixtureSources)); err != nil {
			t.Fatal(err)
		}
		write(t, filepath.Join(f.app, "Info.plist"), info(fixtureID))
		write(t, filepath.Join(f.app, "program"), "built")
		var err error
		if f.digest, err = digest(f.app); err != nil {
			t.Fatal(err)
		}
		change(&f)
		if err := f.check(); (err == nil) != (name == "") {
			t.Errorf("with %q: %v", name, err)
		}
	}
}

func TestPreparedCopyIsBound(t *testing.T) {
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	small := func(id string) Prepared {
		app := filepath.Join(t.TempDir(), "Small.app")
		write(t, filepath.Join(app, "Info.plist"), strings.Replace(testPlist, "dev.example.app", id, 1))
		return Prepared{App: app, Executable: write(t, filepath.Join(app, "program"), "built")}
	}
	for name, change := range map[string]func(app Prepared){
		"":                  func(Prepared) {},
		"a changed program": func(app Prepared) { write(t, app.Executable, "other") },
		"a file more":       func(app Prepared) { write(t, filepath.Join(app.App, "Frameworks/More.dylib"), "x") },
		"another folder with the same files": func(app Prepared) {
			check(os.Rename(app.App, app.App+".old"))
			check(os.CopyFS(app.App, os.DirFS(app.App+".old")))
		},
		"another program with the same content": func(app Prepared) {
			check(os.Rename(write(t, app.App+".new", "built"), app.Executable))
		},
		"a link to the folder": func(app Prepared) {
			check(os.Rename(app.App, app.App+".old"))
			check(os.Symlink(app.App+".old", app.App))
		},
	} {
		app := small(fixtureID)
		c, err := seal(app)
		check(err)
		change(app)
		if err := c.check(); (err == nil) != (name == "") {
			t.Errorf("with %q: %v", name, err)
		}
	}
	if _, err := seal(small("dev.example.app")); err == nil {
		t.Error("took another app for the fixture")
	}
}

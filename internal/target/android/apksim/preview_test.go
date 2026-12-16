package apksim

import (
	"testing"

	"github.com/bmcreations/loupe/internal/target"
)

func TestAppWindowDrawsCountsOnlyTheInstalledPackagesShownWindow(t *testing.T) {
	classes := func(class string) string {
		if class == "com.example.MainActivity" {
			return "com.example"
		}
		return ""
	}
	for _, tc := range []struct {
		name, out string
		want      target.AppWindow
	}{
		{"status bar, no activity", `{"windows":[{"id":1,"title":"StatusBar","shown":true,"drawsFinished":9}]}`, target.AppWindow{}},
		{"app window not drawn", `{"windows":[{"id":2,"activity":"com.example/.Main","shown":true,"drawsFinished":0}]}`, target.AppWindow{Shown: true}},
		{"app window drawn", `{"windows":[{"id":1,"title":"StatusBar","shown":true,"drawsFinished":9},{"id":2,"activity":"com.example/.Main","shown":true,"drawsFinished":3}]}`, target.AppWindow{Shown: true, DrawsFinished: 3}},
		{"another package's window", `{"windows":[{"id":2,"activity":"com.other/.Main","shown":true,"drawsFinished":3}]}`, target.AppWindow{}},
		{"hidden app window", `{"windows":[{"id":2,"activity":"com.example/.Main","shown":false,"drawsFinished":3}]}`, target.AppWindow{}},
		{"bare class of the package", `{"windows":[{"id":2,"activity":"com.example.MainActivity","shown":true,"drawsFinished":2}]}`, target.AppWindow{Shown: true, DrawsFinished: 2}},
		{"not json", `windows: error`, target.AppWindow{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := appWindowDraws([]byte(tc.out), "com.example", classes); got != tc.want {
				t.Fatalf("appWindowDraws = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestHasFatalLineNeedsAndroidRuntimeTag(t *testing.T) {
	fatal := "09-24 22:32:24.264 25170 25170 E AndroidRuntime: FATAL EXCEPTION: main\n" +
		"09-24 22:32:24.264 25170 25170 E AndroidRuntime: java.lang.IllegalStateException: boom\n"
	if !hasFatalLine([]byte(fatal)) {
		t.Fatal("an AndroidRuntime FATAL EXCEPTION line was not found")
	}
	other := "09-24 22:32:24.264 25170 25170 I MyApp: logging the words FATAL EXCEPTION is not a crash\n" +
		"09-24 22:32:24.264 25170 25170 E AndroidRuntime: Shutting down VM\n"
	if hasFatalLine([]byte(other)) {
		t.Fatal("a line from another tag, or AndroidRuntime without FATAL EXCEPTION, counted as fatal")
	}
}

func TestBootSeqIsZeroWhenStoppedAndNewPerRun(t *testing.T) {
	a := NewTarget(NewRuntime(RuntimeConfig{}), Simulator{Name: "pixel", Profile: "phone"})
	if got := a.BootSeq(); got != 0 {
		t.Fatalf("BootSeq with no run = %d, want 0", got)
	}
	a.proc.run = &apksimRun{listening: true, port: 5600, seq: nextBootSeq()}
	first := a.BootSeq()
	a.proc.run = &apksimRun{listening: true, port: 5600, seq: nextBootSeq()}
	if second := a.BootSeq(); first == 0 || second == first {
		t.Fatalf("BootSeq across two runs = %d then %d, want two distinct non-zero values", first, second)
	}
}

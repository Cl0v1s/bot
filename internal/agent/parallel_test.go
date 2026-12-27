package agent

import "testing"

func TestParallelSafe(t *testing.T) {
	if !parallelSafe("browser_fetch", `{"url":"http://a"}`) {
		t.Error("lecture simple : parallélisable")
	}
	for _, c := range [][2]string{{"browser_fetch", `{"url":"http://a","save_to":"/tmp/x"}`}, {"run_shell", `{}`}, {"browser_fetch", `{`}} {
		if parallelSafe(c[0], c[1]) {
			t.Errorf("%v ne doit pas être parallélisé", c)
		}
	}
}

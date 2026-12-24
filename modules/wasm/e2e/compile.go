package wasm_e2e

import (
	"io"
	"os"
	"os/exec"
	"strings"
)

// buildCmd is the tinygo command that builds the test contract into path.
func buildCmd(wkdir string, path string, tags ...string) *exec.Cmd {
	tagFlag := ""
	if len(tags) > 0 {
		tagFlag = " -tags=" + strings.Join(tags, ",")
	}
	//-no-debug
	cmd := exec.Command("bash", "-c", "tinygo build"+tagFlag+" -no-debug -gc=custom -scheduler=none -panic=trap -target=wasm-unknown -o "+path+" .")
	// The guest is its own Go module (modules/wasm/e2e/go_wasm/go.mod),
	// so tinygo must resolve its imports from inside that directory.
	cmd.Dir = wkdir + "/modules/wasm/e2e/go_wasm"
	return cmd
}

func Compile(wkdir string) (string, error) {
	prefix := wkdir + "/modules/wasm/e2e/tmp/"
	path := prefix + "main.wasm"
	cmd := buildCmd(wkdir, path)

	// cmd.Env = append(cmd.Environ(), "GOOS=js")
	// cmd.Env = append(cmd.Env, "GOARCH=wasm")

	cmdOut, err := cmd.StdoutPipe()
	if err != nil {
		return "", err
	}
	go io.Copy(os.Stdout, cmdOut)
	cmdErr, err := cmd.StderrPipe()
	if err != nil {
		return "", err
	}
	go io.Copy(os.Stderr, cmdErr)
	cmdIn, err := cmd.StdinPipe()
	if err != nil {
		return "", err
	}
	go io.Copy(cmdIn, os.Stdin)
	err = cmd.Start()
	if err != nil {
		return "", err
	}
	return path, cmd.Wait()
}

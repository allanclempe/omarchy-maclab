package main

import (
	"errors"
	"os"
	"os/exec"
	"runtime"
	"syscall"

	"github.com/omacom/omarchy-maclab/internal/labtest"
)

// The lines lab test says where it cannot run the suite.
const (
	testOnMacOS = "lab test runs the test suite on the Mac under test, under Omarchy: run it there, with the lab for Linux " +
		"(curl -fsSL https://lab.omarchy-mac.org/install/lab | bash). The suite for macOS is not in lab yet."
	testNoEngine = "This lab carries no test suite: lab test runs on an Apple Silicon Mac under Omarchy, with a Lab release's " +
		"lab for Linux on arm64 (curl -fsSL https://lab.omarchy-mac.org/install/lab | bash)."
	testNoPython = "lab test needs python3, which isn't installed. Install it with: sudo pacman -S python"
)

// labTestCommand is what `lab test ARGS` runs: the engine lab carries, unpacked
// under the person's data folder, with its arguments as they were given.
// It asks no lab and needs no login: the engine uploads and signs in by
// itself, as omarchy-m-test does.
func labTestCommand(goos string, engine []byte, getenv func(string) string, environ []string, lookPath func(string) (string, error), args []string) (argv, env []string, err error) {
	if goos != "linux" {
		return nil, nil, errors.New(testOnMacOS)
	}
	if len(engine) == 0 {
		return nil, nil, errors.New(testNoEngine)
	}
	python, err := lookPath("python3")
	if err != nil {
		return nil, nil, errors.New(testNoPython)
	}
	dir, err := labtest.Dir(getenv)
	if err != nil {
		return nil, nil, err
	}
	prog, err := labtest.Unpack(engine, dir)
	if err != nil {
		return nil, nil, err
	}
	return append([]string{python, prog}, args...), labtest.Env(environ, labtest.MachineKey(getenv)), nil
}

// labTest runs the suite in lab's place, so that the engine has the
// terminal, its signals and its exit status.
func labTest(args []string) error {
	argv, env, err := labTestCommand(runtime.GOOS, labtest.Engine, os.Getenv, os.Environ(), exec.LookPath, args)
	if err != nil {
		return err
	}
	return syscall.Exec(argv[0], argv, env)
}

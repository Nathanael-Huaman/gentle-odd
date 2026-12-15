package tui

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
)

func setTerminalMode(mode string) error {
	cmd := exec.Command("stty", mode)
	cmd.Stdin = os.Stdin
	return cmd.Run()
}

func saveTerminalState() (string, error) {
	cmd := exec.Command("stty", "-g")
	cmd.Stdin = os.Stdin
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

func queryTerminalSize() (int, int) {
	cmd := exec.Command("stty", "size")
	cmd.Stdin = os.Stdin
	out, err := cmd.Output()
	if err != nil {
		return 92, 28
	}
	fields := strings.Fields(strings.TrimSpace(string(out)))
	if len(fields) != 2 {
		return 92, 28
	}
	rows, errR := strconv.Atoi(fields[0])
	cols, errC := strconv.Atoi(fields[1])
	if errR != nil || errC != nil {
		return 92, 28
	}
	return cols, rows
}

func readKey(buf []byte) Key {
	if len(buf) == 0 {
		return ""
	}
	switch buf[0] {
	case 3:
		return KeyCtrlC
	case 9:
		return KeyTab
	case 13, 10:
		return KeyEnter
	case 32:
		return KeySpace
	case 127, 8:
		return KeyBackspace
	case 27:
		if len(buf) >= 3 && (buf[1] == '[' || buf[1] == 'O') {
			switch buf[2] {
			case 'A':
				return KeyUp
			case 'B':
				return KeyDown
			case 'C':
				return KeyRight
			case 'D':
				return KeyLeft
			}
		}
		return KeyEsc
	default:
		return Key(strings.ToLower(string(buf[0])))
	}
}

// RunCLI launches the interactive terminal UI (`gentle-odd` / `gentle-odd ui`) or prints a static snapshot (`--snapshot`).
func RunCLI(args []string) error {
	fs := flag.NewFlagSet("ui", flag.ContinueOnError)
	cwd := fs.String("cwd", "", "workspace directory")
	snapshot := fs.Bool("snapshot", false, "print a non-interactive status snapshot and exit")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	dir := strings.TrimSpace(*cwd)
	if dir == "" {
		dir, _ = os.Getwd()
	}

	models, live := FetchAvailableModels()
	app := NewApp(dir, models, live)

	if *snapshot || !isTerminal(os.Stdin) {
		fmt.Print(strings.ReplaceAll(app.Render(), "\r\n", "\n"))
		return nil
	}

	saved, err := saveTerminalState()
	if err != nil {
		fmt.Print(strings.ReplaceAll(app.Render(), "\r\n", "\n"))
		return nil
	}

	w, h := queryTerminalSize()
	app.SetSize(w, h)

	restore := func() {
		fmt.Print("\x1b[?25h\x1b[?1049l")
		_ = setTerminalMode(saved)
	}
	defer restore()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-sigCh
		restore()
		os.Exit(0)
	}()

	var mu sync.Mutex

	winchCh := make(chan os.Signal, 1)
	signal.Notify(winchCh, syscall.SIGWINCH)
	go func() {
		for range winchCh {
			nw, nh := queryTerminalSize()
			mu.Lock()
			app.SetSize(nw, nh)
			frame := app.Render()
			mu.Unlock()
			fmt.Print("\x1b[H\x1b[2J" + frame)
		}
	}()

	if err := setTerminalMode("raw"); err != nil {
		return err
	}
	_ = setTerminalMode("-echo")

	fmt.Print("\x1b[?1049h\x1b[?25l")

	buf := make([]byte, 8)
	for {
		mu.Lock()
		if app.Quit {
			mu.Unlock()
			break
		}
		frame := app.Render()
		mu.Unlock()
		fmt.Print("\x1b[H\x1b[2J" + frame)
		n, err := os.Stdin.Read(buf)
		if err != nil || n == 0 {
			break
		}
		k := readKey(buf[:n])
		mu.Lock()
		app.HandleKey(k)
		mu.Unlock()
	}
	return nil
}

func isTerminal(f *os.File) bool {
	info, err := f.Stat()
	if err != nil {
		return false
	}
	return (info.Mode() & os.ModeCharDevice) != 0
}

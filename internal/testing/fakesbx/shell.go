package fakesbx

import (
	"bufio"
	"strconv"
	"strings"
)

// EchoShell is the fake login shell. For each input line it runs every
// "; "-separated command: "echo X" writes X and a CRLF, "exit N" exits with
// N. It exits 0 at end of input and 129 when hung up.
func EchoShell(p *Proc) int {
	lines := make(chan string)
	go func() {
		defer close(lines)
		sc := bufio.NewScanner(p.Stdin)
		sc.Split(scanLines)
		for sc.Scan() {
			lines <- sc.Text()
		}
	}()
	for {
		select {
		case <-p.Done:
			return 129
		case line, ok := <-lines:
			if !ok {
				return 0
			}
			for _, cmd := range strings.Split(line, ";") {
				cmd = strings.TrimSpace(cmd)
				switch {
				case strings.HasPrefix(cmd, "echo "):
					_, _ = p.Stdout.Write([]byte(strings.TrimPrefix(cmd, "echo ") + "\r\n"))
				case strings.HasPrefix(cmd, "exit"):
					code, _ := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(cmd, "exit")))
					return code
				}
			}
		}
	}
}

// scanLines splits on LF or CR, as a terminal sends Enter as CR.
func scanLines(data []byte, atEOF bool) (int, []byte, error) {
	for i, b := range data {
		if b == '\n' || b == '\r' {
			return i + 1, data[:i], nil
		}
	}
	if atEOF && len(data) > 0 {
		return len(data), data, nil
	}
	return 0, nil, nil
}

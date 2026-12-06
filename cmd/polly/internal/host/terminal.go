package host

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"strings"

	"golang.org/x/term"
)

var TerminalFD = term.IsTerminal

func PromptYesNo(prompt string, defaultValue bool) bool {
	return PromptYesNoWithReader(prompt, defaultValue, bufio.NewReader(os.Stdin))
}

func PromptYesNoWithReader(prompt string, defaultValue bool, reader *bufio.Reader) bool {
	var promptStr string
	if defaultValue {
		promptStr = fmt.Sprintf("%s (Y/n): ", prompt)
	} else {
		promptStr = fmt.Sprintf("%s (y/N): ", prompt)
	}

	fmt.Fprint(os.Stderr, promptStr)
	response, err := ReadLine(reader)
	if err != nil {
		return false
	}
	response = strings.TrimSpace(strings.ToLower(response))
	if response == "" {
		return defaultValue
	}
	return response == "y" || response == "yes"
}

func PromptYesNoAllWithReader(out io.Writer, prompt string, reader *bufio.Reader) byte {
	fmt.Fprintf(out, "%s (Y/n/a): ", prompt)
	response, err := ReadLine(reader)
	if err != nil {
		return 'n'
	}
	response = strings.TrimSpace(strings.ToLower(response))
	switch response {
	case "", "y", "yes":
		return 'y'
	case "a", "all":
		return 'a'
	default:
		return 'n'
	}
}

func IsTerminal() bool {
	return TerminalFD(int(os.Stdout.Fd())) && TerminalFD(int(os.Stderr.Fd()))
}

func CanPromptOnStdin() bool {
	return TerminalFD(int(os.Stdin.Fd())) && TerminalFD(int(os.Stderr.Fd()))
}

func ReadLine(reader *bufio.Reader) (string, error) {
	line, err := reader.ReadString('\n')
	if err == nil {
		return strings.TrimRight(line, "\r\n"), nil
	}
	if err == io.EOF && line != "" {
		return strings.TrimRight(line, "\r\n"), nil
	}
	return "", err
}

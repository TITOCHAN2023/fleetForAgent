package pane

import "strings"

// BuildWindowsCmdLine formats a raw Windows command line for cmd.exe without
// letting Go's syscall.EscapeArg turn embedded double quotes into \" (which
// cmd.exe does not recognize).
//
// With /D /S /C "<command>", cmd.exe disables AutoRun (/D), forces outer-quote
// stripping (/S), strips exactly the leading and trailing quote we add, and
// passes everything inside verbatim to cmd's parser.
func BuildWindowsCmdLine(comspec, command string) string {
	exe := strings.TrimSpace(comspec)
	if exe == "" {
		exe = "cmd.exe"
	}
	if strings.ContainsAny(exe, " \t") && !(strings.HasPrefix(exe, `"`) && strings.HasSuffix(exe, `"`)) {
		exe = `"` + exe + `"`
	}
	return exe + ` /D /S /C "` + command + `"`
}

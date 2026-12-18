package manager

import (
	"io"
	"regexp"
	"strconv"
)

var fakeMarkerPrefixPattern = regexp.MustCompile(`(mcp_[0-9a-f]+_)MCP_PGID(?:'| )`)

// fakeExecStdin reads the POSIX script a client sends via "sh -s" and extracts
// the random start-marker prefix so a fake SSH server can answer like the
// real wrapper does.
func fakeExecStdin(ch io.Reader) string {
	data, _ := io.ReadAll(io.LimitReader(ch, 1<<20))
	m := fakeMarkerPrefixPattern.FindSubmatch(data)
	if len(m) < 2 {
		return ""
	}
	return string(m[1])
}

func fakeMarkerLine(prefix string) string {
	if prefix == "" {
		return ""
	}
	return prefix + "MCP_PGID " + strconv.Itoa(1000) + "\n"
}

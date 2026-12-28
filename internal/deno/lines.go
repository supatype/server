package deno

import (
	"bufio"
	"io"
)

// maxLogLine is how much of one output line is kept.
const maxLogLine = 64 * 1024

// eachLine calls onLine with every line of r until r ends, without its line ending. A line longer than
// maxLogLine is cut there and the rest of it is read and dropped. It must never stop early: the worker
// blocks on its next write once nobody empties the pipe, and then answers no request.
func eachLine(r io.Reader, onLine func(string)) {
	reader := bufio.NewReaderSize(r, maxLogLine)
	for {
		line, more, err := reader.ReadLine()
		if err != nil {
			return
		}
		onLine(string(line))
		for more && err == nil {
			_, more, err = reader.ReadLine()
		}
	}
}

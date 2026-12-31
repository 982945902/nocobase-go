// extract-worker cooks the static JavaScript template from workerSource in the
// notification-web-push plugin. The Go handler supplies the options prelude.
package main

import (
	"bytes"
	"fmt"
	"log"
	"os"
)

const prelude = "\n    `const options = ${JSON.stringify(options)};\\n` +\n    `"

func main() {
	if len(os.Args) != 3 {
		log.Fatal("usage: extract-worker <worker.ts> <push-worker.js>")
	}
	source, err := os.ReadFile(os.Args[1])
	if err != nil {
		log.Fatal(err)
	}
	body, err := extract(source)
	if err != nil {
		log.Fatal(err)
	}
	if err := os.WriteFile(os.Args[2], body, 0644); err != nil {
		log.Fatal(err)
	}
}

func extract(source []byte) ([]byte, error) {
	_, literal, ok := bytes.Cut(source, []byte(prelude))
	if !ok {
		return nil, fmt.Errorf("workerSource options prelude not found")
	}
	body := make([]byte, 0, len(literal))
	for i := 0; i < len(literal); i++ {
		char := literal[i]
		switch char {
		case '`':
			if !bytes.HasPrefix(literal[i+1:], []byte("\n  );")) {
				return nil, fmt.Errorf("workerSource must end with the static worker template")
			}
			return body, nil
		case '$':
			if i+1 < len(literal) && literal[i+1] == '{' {
				return nil, fmt.Errorf("interpolation in the static worker template")
			}
		case '\\':
			i++
			if i == len(literal) {
				return nil, fmt.Errorf("incomplete escape in the worker template")
			}
			char = literal[i]
			switch char {
			case '`', '$', '\\':
			default:
				return nil, fmt.Errorf("unsupported worker template escape: \\%c", char)
			}
		}
		body = append(body, char)
	}
	return nil, fmt.Errorf("unterminated worker template")
}

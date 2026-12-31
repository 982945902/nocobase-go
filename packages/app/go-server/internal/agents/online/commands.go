package online

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"mvdan.cc/sh/v3/interp"
)

var virtualCommands = []string{"cat", "cp", "env", "find", "grep", "head", "ls", "mkdir", "seq", "sleep", "touch", "wc"}

func (e *Execution) shellCommand(ctx context.Context, v *virtualFS, argv []string) error {
	h := interp.HandlerCtx(ctx)
	name, args := argv[0], argv[1:]
	fail := func(err error) error {
		fmt.Fprintf(h.Stderr, "%s: %v\n", name, err)
		return interp.Exit(1)
	}
	if name == e.service.commandName && e.service.handler != nil {
		return e.appCommand(ctx, v, args)
	}
	switch name {
	case "__virtual_lookup":
		if len(args) < 2 {
			return interp.Exit(2)
		}
		if args[0] == "command" {
			if args[1] != "-v" {
				return interp.Exit(2)
			}
			args = args[2:]
		} else {
			args = args[1:]
		}
		for _, command := range args {
			if !slices.Contains(virtualCommands, command) && !interp.IsBuiltin(command) && !(command == e.service.commandName && e.service.handler != nil) {
				return interp.Exit(1)
			}
			fmt.Fprintln(h.Stdout, command)
		}
	case "ls":
		if len(args) == 0 {
			args = []string{"."}
		}
		for _, name := range args {
			info, err := v.stat(ctx, name, false)
			if err != nil {
				return fail(err)
			}
			if !info.IsDir() {
				fmt.Fprintln(h.Stdout, name)
				continue
			}
			entries, err := v.dir(ctx, name)
			if err != nil {
				return fail(err)
			}
			for _, entry := range entries {
				fmt.Fprintln(h.Stdout, entry.Name())
			}
		}
	case "cp":
		if len(args) != 2 {
			return fail(fs.ErrInvalid)
		}
		if err := virtualCopy(ctx, v, args[0], args[1]); err != nil {
			return fail(err)
		}
	case "env":
		if len(args) != 0 {
			return fail(fs.ErrInvalid)
		}
		for key, value := range h.Env.Each {
			if value.Exported && value.IsSet() {
				fmt.Fprintf(h.Stdout, "%s=%s\n", key, value.String())
			}
		}
	case "seq":
		if err := virtualSeq(ctx, h.Stdout, args); err != nil {
			return fail(err)
		}
	case "sleep":
		if len(args) != 1 {
			return fail(fs.ErrInvalid)
		}
		duration, err := time.ParseDuration(args[0] + "s")
		if err != nil || duration < 0 {
			return fail(fs.ErrInvalid)
		}
		timer := time.NewTimer(duration)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
		}
	case "find":
		if err := runFind(ctx, v, h.Stdout, args); err != nil {
			return fail(err)
		}
	case "mkdir", "touch":
		parents := name == "mkdir" && len(args) > 0 && args[0] == "-p"
		if parents {
			args = args[1:]
		}
		if len(args) == 0 {
			return fail(fs.ErrInvalid)
		}
		for _, file := range args {
			if name == "mkdir" {
				if err := v.mkdir(ctx, file, parents); err != nil {
					return fail(err)
				}
			} else {
				opened, err := v.open(ctx, file, os.O_CREATE|os.O_WRONLY, 0600)
				if err != nil {
					return fail(err)
				}
				opened.Close()
			}
		}
	case "cat", "head", "grep", "wc":
		return streamCommand(ctx, v, h, name, args)
	default:
		fmt.Fprintln(h.Stderr, "Command is unavailable in the sandbox.")
		return interp.Exit(127)
	}
	return nil
}

func runFind(ctx context.Context, v *virtualFS, out io.Writer, args []string) error {
	var roots []string
	for len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		roots = append(roots, args[0])
		args = args[1:]
	}
	if len(roots) == 0 {
		roots = []string{"."}
	}
	pattern, kind := "*", ""
	for len(args) >= 2 {
		switch args[0] {
		case "-name":
			pattern = args[1]
		case "-type":
			kind = args[1]
			if kind != "f" && kind != "d" {
				return fs.ErrInvalid
			}
		default:
			return fs.ErrInvalid
		}
		args = args[2:]
	}
	if len(args) != 0 {
		return fs.ErrInvalid
	}
	for _, root := range roots {
		if err := virtualFind(ctx, v, out, root, pattern, kind); err != nil {
			return err
		}
	}
	return nil
}

func virtualCopy(ctx context.Context, v *virtualFS, source, target string) error {
	from, err := virtualPath(ctx, source)
	if err != nil {
		return err
	}
	to, err := virtualPath(ctx, target)
	if err != nil || from == to {
		return fs.ErrInvalid
	}
	input, err := v.open(ctx, from, os.O_RDONLY, 0)
	if err != nil {
		return err
	}
	defer input.Close()
	output, err := v.open(ctx, to, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer output.Close()
	_, err = io.Copy(output, input)
	return err
}

func virtualSeq(ctx context.Context, out io.Writer, args []string) error {
	if len(args) == 0 || len(args) > 2 {
		return fs.ErrInvalid
	}
	first, last := int64(1), int64(0)
	var err error
	if len(args) == 2 {
		first, err = strconv.ParseInt(args[0], 10, 32)
		if err != nil {
			return fs.ErrInvalid
		}
	}
	last, err = strconv.ParseInt(args[len(args)-1], 10, 32)
	if err != nil || last-first > 100000 {
		return fs.ErrInvalid
	}
	for value := first; value <= last; value++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		if _, err := fmt.Fprintln(out, value); err != nil {
			return err
		}
	}
	return nil
}

func virtualFind(ctx context.Context, v *virtualFS, out io.Writer, root, pattern, kind string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	info, err := v.stat(ctx, root, false)
	if err != nil {
		return err
	}
	match, err := path.Match(pattern, info.Name())
	if err != nil {
		return err
	}
	if match && (kind == "" || (kind == "d") == info.IsDir()) {
		if _, err := fmt.Fprintln(out, root); err != nil {
			return err
		}
	}
	if !info.IsDir() {
		return nil
	}
	entries, err := v.dir(ctx, root)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if err := virtualFind(ctx, v, out, path.Join(root, entry.Name()), pattern, kind); err != nil {
			return err
		}
	}
	return nil
}

func streamCommand(ctx context.Context, v *virtualFS, h interp.HandlerContext, command string, args []string) error {
	fail := func(err error) error {
		fmt.Fprintf(h.Stderr, "%s: %v\n", command, err)
		return interp.Exit(2)
	}
	var matches *regexp.Regexp
	lineNumbers, invert := false, false
	amount := 10
	if command == "grep" {
		expression := ""
		for len(args) > 0 && strings.HasPrefix(args[0], "-") && args[0] != "-" {
			flags := args[0]
			args = args[1:]
			if flags == "--" {
				break
			}
			for _, flag := range flags[1:] {
				switch flag {
				case 'i':
					expression = "(?i)"
				case 'n':
					lineNumbers = true
				case 'v':
					invert = true
				case 'E':
				default:
					return fail(fs.ErrInvalid)
				}
			}
		}
		if len(args) == 0 {
			return fail(fs.ErrInvalid)
		}
		var err error
		matches, err = regexp.Compile(expression + args[0])
		if err != nil {
			return fail(fs.ErrInvalid)
		}
		args = args[1:]
	}
	if command == "head" && len(args) >= 2 && args[0] == "-n" {
		var err error
		amount, err = strconv.Atoi(args[1])
		if err != nil || amount < 0 {
			return fail(fs.ErrInvalid)
		}
		args = args[2:]
	}
	linesOnly := command == "wc" && len(args) > 0 && args[0] == "-l"
	if linesOnly {
		args = args[1:]
	}
	if len(args) == 0 {
		args = []string{"-"}
	}
	matched := false
	for _, name := range args {
		if err := ctx.Err(); err != nil {
			return err
		}
		var in io.Reader = h.Stdin
		close := func() {}
		if name != "-" {
			file, err := v.open(ctx, name, os.O_RDONLY, 0)
			if err != nil {
				return fail(err)
			}
			in, close = file, func() { file.Close() }
		}
		if in == nil {
			in = strings.NewReader("")
		}
		if command == "cat" {
			_, err := io.Copy(h.Stdout, in)
			close()
			if err != nil {
				return err
			}
			continue
		}
		reader := bufio.NewReader(in)
		lines, words, size := 0, 0, 0
		for command != "head" || lines < amount {
			line, err := reader.ReadString('\n')
			if line != "" {
				lines++
				size += len(line)
				if command == "wc" {
					words += len(strings.Fields(line))
				}
				if command == "head" || command == "grep" && matches.MatchString(strings.TrimSuffix(line, "\n")) != invert {
					matched = true
					if lineNumbers {
						fmt.Fprintf(h.Stdout, "%d:", lines)
					}
					if _, writeErr := io.WriteString(h.Stdout, line); writeErr != nil {
						close()
						return writeErr
					}
				}
			}
			if err != nil {
				if err != io.EOF {
					close()
					return fail(err)
				}
				if command == "wc" && line != "" {
					lines--
				}
				break
			}
			if err := ctx.Err(); err != nil {
				close()
				return err
			}
		}
		close()
		if command == "wc" {
			if linesOnly {
				fmt.Fprintln(h.Stdout, lines)
			} else {
				fmt.Fprintf(h.Stdout, "%d %d %d\n", lines, words, size)
			}
		}
	}
	if command == "grep" && !matched {
		return interp.Exit(1)
	}
	return nil
}

// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package migrate

import (
	"bufio"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"sigs.k8s.io/yaml"
)

// errStopped is returned when the operator declines the steps.
var errStopped = errors.New("stopped; nothing changed")

// step is one change a command makes. A step with argv runs that helm command.
type step struct {
	text string
	argv []string
}

func (m *Migrator) printSteps(steps []step) {
	for i, s := range steps {
		text := s.text
		if s.argv != nil {
			text = shellJoin(s.argv)
		}
		m.printf("  %d. %s", i+1, text)
	}
}

// shellJoin renders a command line the way a shell takes it.
func shellJoin(argv []string) string {
	out := make([]string, len(argv))
	for i, a := range argv {
		if a != "" && strings.Trim(a, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_./:=@%+,-") == "" {
			out[i] = a
			continue
		}
		out[i] = "'" + strings.ReplaceAll(a, "'", `'\''`) + "'"
	}
	return strings.Join(out, " ")
}

// review asks the operator to confirm the steps printed before it. Once they confirm, check
// runs, and on a failed check they are asked again, so that they can fix what it reports.
// With yes, check runs once and nothing is asked.
func (m *Migrator) review(yes bool, question string, check func() error) error {
	if check == nil {
		check = func() error { return nil }
	}
	if yes {
		return check()
	}
	if !m.opts.Interactive || m.opts.In == nil {
		return errors.New("these steps change the cluster: confirm them in a terminal, or pass --yes")
	}
	for {
		ok, err := m.ask(question)
		if err != nil {
			return err
		}
		if !ok {
			return errStopped
		}
		err = check()
		if err == nil {
			return nil
		}
		m.printf("%v", err)
		question = "Fix the files, then type yes to check them again, or no to stop:"
	}
}

func (m *Migrator) ask(question string) (bool, error) {
	if m.in == nil {
		m.in = bufio.NewReader(m.opts.In)
	}
	for {
		fmt.Fprint(m.opts.Out, question+" ")
		line, err := m.in.ReadString('\n')
		switch strings.ToLower(strings.TrimSpace(line)) {
		case "yes":
			return true, nil
		case "no":
			return false, nil
		}
		if err != nil {
			fmt.Fprintln(m.opts.Out)
			return false, errStopped
		}
	}
}

// valuesFile is a values file relocate writes for the operator to review and install with.
type valuesFile struct {
	path string
	// written is false when the file was kept from an earlier run.
	written bool
}

// writeValues writes values to path unless the file exists, readable by its owner only.
func writeValues(path, header string, values map[string]any) (bool, error) {
	if _, err := os.Stat(path); err == nil {
		return false, nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return false, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return false, err
	}
	data, err := yaml.Marshal(values)
	if err != nil {
		return false, err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return false, err
	}
	if _, err := f.Write(append([]byte(header), data...)); err != nil {
		_ = f.Close()
		return false, err
	}
	return true, f.Close()
}

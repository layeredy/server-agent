package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

func prepareUpdate(file *os.File, info os.FileInfo) error {
	return file.Chmod(info.Mode().Perm())
}

func replaceAgent(staged, executable string) error {
	dir, err := os.MkdirTemp(filepath.Dir(executable), ".layeredy-previous-*")
	if err != nil {
		return err
	}
	backup := filepath.Join(dir, filepath.Base(executable))
	if err := os.Rename(executable, backup); err != nil {
		os.Remove(dir)
		return err
	}
	if err := os.Rename(staged, executable); err != nil {
		if restoreErr := os.Rename(backup, executable); restoreErr != nil {
			return errors.Join(err, fmt.Errorf("restore previous agent from %s: %w", backup, restoreErr))
		}
		os.Remove(dir)
		return err
	}
	return nil
}

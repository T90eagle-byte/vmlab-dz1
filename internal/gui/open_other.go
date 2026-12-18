//go:build !windows

package gui

import "errors"

func openMaterial(string) error {
	return errors.New("открытие материалов поддерживается в Windows")
}

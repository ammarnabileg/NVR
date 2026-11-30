//go:build windows

package webui

import "log"

func logf(f string, a ...any) { log.Printf(f, a...) }

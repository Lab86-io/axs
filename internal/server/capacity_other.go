//go:build !linux && !darwin

package server

import "github.com/Lab86-io/access/internal/wire"

func measureCapacity(*wire.Capacity) {}

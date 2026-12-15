package main

import (
	"math"
	"time"
)

func mathFloat32bits(f float32) uint32 { return math.Float32bits(f) }

func nowUnix() int64 { return time.Now().Unix() }

func (a adjVal) withFlag(f uint32) adjVal { a.flags |= f; return a }

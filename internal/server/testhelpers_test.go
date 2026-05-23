package server

import (
	"bytes"
	"strconv"
	"time"
)

func nowUnix() string             { return strconv.FormatInt(time.Now().Unix(), 10) }
func bytesReader(b []byte) *bytes.Reader { return bytes.NewReader(b) }

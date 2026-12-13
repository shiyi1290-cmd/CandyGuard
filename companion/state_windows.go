package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"unsafe"
)

type blob struct {
	size uint32
	data *byte
}

var crypt = syscall.NewLazyDLL("crypt32.dll")

func seal(b []byte, encrypt bool) ([]byte, error) {
	if len(b) == 0 || len(b) > 8<<20 {
		return nil, errors.New("无效的数据长度")
	}
	proc := "CryptProtectData"
	if !encrypt {
		proc = "CryptUnprotectData"
	}
	in := blob{uint32(len(b)), &b[0]}
	var out blob
	// Current-user DPAPI, never machine-wide. UI_FORBIDDEN prevents blocking a background check.
	ok, _, err := crypt.NewProc(proc).Call(uintptr(unsafe.Pointer(&in)), 0, 0, 0, 0, 1, uintptr(unsafe.Pointer(&out)))
	runtime.KeepAlive(b)
	if ok == 0 {
		return nil, err
	}
	defer syscall.LocalFree(syscall.Handle(unsafe.Pointer(out.data)))
	return append([]byte(nil), unsafe.Slice(out.data, int(out.size))...), nil
}
func writeState(path string, s State) error {
	raw, e := json.Marshal(s)
	if e != nil {
		return e
	}
	data, e := seal(raw, true)
	if e != nil {
		return e
	}
	f, e := os.CreateTemp(filepath.Dir(path), "state-*.tmp")
	if e != nil {
		return e
	}
	name := f.Name()
	defer os.Remove(name)
	if _, e = f.Write(data); e == nil {
		e = f.Sync()
	}
	closeErr := f.Close()
	if e != nil {
		return e
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(name, path)
}
func openState(path string, port int) (State, error) {
	raw, e := os.ReadFile(path)
	if os.IsNotExist(e) {
		s := initial()
		if e = validate(&s.Settings, port); e != nil {
			return State{}, e
		}
		return s, writeState(path, s)
	}
	if e != nil {
		return State{}, e
	}
	data, e := seal(raw, false)
	if e != nil {
		return State{}, e
	}
	var s State
	if json.Unmarshal(data, &s) != nil || s.Version != 1 {
		return State{}, errors.New("配置不可用")
	}
	// A plan previously left enabled by 3.1 must not silently increase fan-out.
	if s.Settings.Concurrency == 0 && s.Manager.Enabled {
		s.Settings.Concurrency = 1
	}
	if validate(&s.Settings, port) != nil {
		return State{}, errors.New("配置不可用")
	}
	return s, nil
}

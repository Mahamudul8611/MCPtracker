//go:build !windows

package main

func osProtect([]byte) ([]byte, error)   { return nil, errNotSealed }
func osUnprotect([]byte) ([]byte, error) { return nil, errNotSealed }

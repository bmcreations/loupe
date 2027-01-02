//go:build !darwin

package iosapp

func processes() ([]process, error) { return nil, nil }

func processByID(int) (process, bool) { return process{}, false }

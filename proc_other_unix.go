//go:build !windows && !darwin

package main

// fastLookup: none here; ancestry uses one ps call.
func fastLookup() func(int) (int, string, string, bool) { return nil }

//go:build !unix

package web

func diskUsage(string) diskJSON { return diskJSON{} }

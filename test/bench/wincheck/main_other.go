//go:build !windows

package main

import "fmt"

func main() { fmt.Println("wincheck measures NTFS behaviour; run it on Windows") }

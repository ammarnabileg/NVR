//go:build !windows

package main

import "fmt"

func main() { fmt.Println("viewer is a Windows application; build with GOOS=windows GOARCH=amd64") }

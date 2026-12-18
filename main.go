package main

import (
	"os"

	"dfs-eval/internal/app"
)

func main() {
	os.Exit(app.Main(os.Args[1:]))
}

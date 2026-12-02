package main

import (
	"context"
	"fmt"
	"os"

	"github.com/abihf/cbuild/internal/frontend"
	"github.com/moby/buildkit/frontend/gateway/grpcclient"
)

func main() {
	if err := grpcclient.RunFromEnvironment(context.Background(), frontend.Build); err != nil {
		fmt.Fprintln(os.Stderr, "cbuild:", err)
		os.Exit(1)
	}
}

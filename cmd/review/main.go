package main

import (
	"errors"
	"os"

	"github.com/alansikora/codecanary/cmd/review/cli"
	"github.com/alansikora/codecanary/internal/telemetry"
)

var version = "dev"

func main() {
	cli.Version = version
	err := cli.Execute()
	telemetry.Wait()
	if err != nil {
		var exit *cli.ExitError
		if errors.As(err, &exit) {
			os.Exit(exit.Code)
		}
		os.Exit(1)
	}
}

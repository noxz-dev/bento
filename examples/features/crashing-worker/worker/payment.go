package main

import (
	"fmt"
	"os"
)

// init checks a setting that nobody added to the catalog.
func init() {
	if os.Getenv("PAYMENT_URL") == "" {
		fmt.Println("worker: PAYMENT_URL is not set, cannot reach the payment provider")
		os.Exit(1)
	}
}

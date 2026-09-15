package services

import (
	"os"
	"strings"
)

// httpDispatch reports whether background work should be POSTed directly to the
// service that performs it instead of published to Kafka. Deployments without a
// broker set DISPATCH_MODE=http; local development keeps the queue.
func httpDispatch() bool {
	return strings.EqualFold(os.Getenv("DISPATCH_MODE"), "http")
}

// scraperBaseURL is where scrape requests go under HTTP dispatch — jobscrapper's
// standalone worker, which exposes the same request shape the Kafka topic took.
func scraperBaseURL() string {
	base := os.Getenv("SCRAPER_URL")
	if base == "" {
		return "http://localhost:3000"
	}
	return strings.TrimRight(base, "/")
}

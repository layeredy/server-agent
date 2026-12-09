//go:build !devhttp

package main

// disallow http in production environments
const devHTTPBuild = false

//go:build !darwin

package computer

import "fmt"

// NewDarwinBackend keeps backend selection cross-compilable. The concrete
// implementation is only available in macOS builds.
func NewDarwinBackend() (Backend, error) {
	return nil, fmt.Errorf("computer: macOS backend requires a macOS build")
}

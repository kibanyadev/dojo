package runnerapi

import "errors"

// Generate is unavailable here: the certificate job runs only in a Linux container, where Unix
// modes and owners exist.
func Generate(CertOptions) (Result, error) {
	return Result{}, errors.New("runner certificates are generated only on Linux")
}

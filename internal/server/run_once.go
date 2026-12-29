package server

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"sync"

	"github.com/rs/zerolog/log"
	"github.com/vince-riv/argo-diff/internal/config"
	"github.com/vince-riv/argo-diff/internal/process_event"
	"github.com/vince-riv/argo-diff/internal/scm"
	"github.com/vince-riv/argo-diff/internal/webhook"
)

// redactEnvValue returns a redacted version of an environment variable value.
// Sensitive values go through config.RedactValue().
// Returns "<not set>" if the variable is not set.
func redactEnvValue(key string, isSensitive bool) string {
	value := os.Getenv(key)
	if value == "" {
		return "<not set>"
	}
	if !isSensitive {
		return value
	}
	return config.RedactValue(value)
}

// logEnvironmentVariables logs all relevant environment variables for debugging,
// redacting sensitive values.
func logEnvironmentVariables() {
	log.Debug().Msg("=== Environment Variables ===")

	// Sensitive variables - redacted
	for _, key := range config.SensitiveEnvVars {
		log.Debug().Str(key, redactEnvValue(key, true)).Msg("")
	}

	// Non-sensitive variables - show full value
	for _, key := range config.NonSensitiveEnvVars {
		log.Debug().Str(key, redactEnvValue(key, false)).Msg("")
	}

	log.Debug().Msg("=== End Environment Variables ===")
}

func eventInfoFromFile(filePath string) (*webhook.EventInfo, error) {
	var reader io.Reader

	if filePath == "-" {
		// read from stdin
		reader = os.Stdin
	} else {
		// read from file
		file, err := os.Open(filePath)
		if err != nil {
			return nil, fmt.Errorf("failed to open file: %w", err)
		}
		defer file.Close()
		reader = file
	}

	var evt webhook.EventInfo
	decoder := json.NewDecoder(reader)
	if err := decoder.Decode(&evt); err != nil {
		return nil, fmt.Errorf("failed to decode JSON: %w", err)
	}
	return &evt, nil
}

func ProcessFileEvent(filePath string, devMode bool) error {
	log.Debug().Msgf("processFileEvent('%s')", filePath)
	logEnvironmentVariables()
	evtp, err := eventInfoFromFile(filePath)
	if err != nil {
		log.Error().Err(err).Msgf("Failed to read event from %s", filePath)
		return err
	}
	log.Info().Msgf("Processing event data from %s: %+v", filePath, *evtp)
	p, err := scm.Lookup(evtp.Provider)
	if err != nil {
		return err
	}

	wg := sync.WaitGroup{}
	wg.Add(1)
	go process_event.ProcessCodeChange(p, *evtp, devMode, &wg, &err)
	wg.Wait()
	return err
}

// ProcessCI runs once for the change request described by provider p's CI
// environment (eg: GitHub Actions). Commit statuses are skipped there; the
// returned error is the job's verdict.
func ProcessCI(p scm.Provider) error {
	log.Debug().Msgf("ProcessCI(%s)", p.Name())
	logEnvironmentVariables()
	evt, err := p.EventFromCIEnv()
	if err != nil {
		return err
	}
	wg := sync.WaitGroup{}
	wg.Add(1)
	go process_event.ProcessCodeChange(p, evt, true, &wg, &err)
	wg.Wait()
	return err
}

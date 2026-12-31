package provider

import (
	"errors"
	"fmt"
	"io"

	adkagent "google.golang.org/adk/v2/agent"
)

// Close releases the provider agent. It is safe to call more than once.
func (maintainer *RuntimeMaintainer) Close() error {
	if maintainer == nil {
		return nil
	}
	maintainer.mu <- struct{}{}
	defer func() { <-maintainer.mu }()
	maintainer.closed = true
	if maintainer.cancel != nil {
		maintainer.cancel()
	}
	var failures []error
	if maintainer.runtime != nil {
		if err := closeMaintainerRuntime(maintainer.runtime); err != nil {
			failures = append(failures, err)
		} else {
			maintainer.runtime = nil
		}
	}
	var pending []*maintainerRuntime
	for _, runtime := range maintainer.cleanup {
		if err := closeMaintainerRuntime(runtime); err != nil {
			failures = append(failures, err)
			pending = append(pending, runtime)
		}
	}
	maintainer.cleanup = pending
	return errors.Join(failures...)
}

func closeMaintainerRuntime(runtime *maintainerRuntime) error {
	if runtime.closer == nil {
		return nil
	}
	if err := runtime.closer.Close(); err != nil {
		return fmt.Errorf("close maintainer provider: %w", err)
	}
	runtime.closer = nil
	return nil
}

// Failed setup retains any cleanup that failed, preventing another runtime build.
func (maintainer *RuntimeMaintainer) discardRuntime(runtime *maintainerRuntime) {
	if err := closeMaintainerRuntime(runtime); err != nil {
		maintainer.cleanup = append(maintainer.cleanup, runtime)
	}
}

func (maintainer *RuntimeMaintainer) discardAgent(agent adkagent.Agent) {
	closer, _ := agent.(io.Closer)
	maintainer.discardRuntime(&maintainerRuntime{closer: closer})
}

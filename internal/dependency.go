package internal

import (
	"context"
	"fmt"
)

type dependency struct {
	okMap  map[string]chan struct{}
	nokMap map[string]chan struct{}
}

func newDependency(conf config) dependency {
	d := dependency{
		okMap:  make(map[string]chan struct{}, len(conf.Checks)),
		nokMap: make(map[string]chan struct{}, len(conf.Checks)),
	}

	for name := range conf.Checks {
		d.okMap[name] = make(chan struct{})
		d.nokMap[name] = make(chan struct{})
	}

	return d
}

func (d dependency) ok(name string) {
	close(d.okMap[name])
}

func (d dependency) notOk(name string) {
	close(d.nokMap[name])
}

// settle tells the checks depending on name whether they may run, given its
// fresh or reused status. DependsOn promises to run them only after a status
// of OK (see README), so any other status fails them. That includes UNKNOWN,
// the status of a check that was itself skipped for a failed dependency: when
// that result is reused (RunInterval), its own dependencies are not consulted
// again, so its status has to pass the failure down the chain.
func (d dependency) settle(name string, status nagiosCode) {
	if status == nagiosOk {
		d.ok(name)
	} else {
		d.notOk(name)
	}
}

// Wait for all dependant checks to be executed!
func (d dependency) wait(ctx context.Context, dependencies []string) error {
	for _, dep := range dependencies {
		if _, ok := d.okMap[dep]; !ok {
			// We sent an error mail already via config.sanityCheck for this case.
			continue
		}
		select {
		case <-d.okMap[dep]:
		case <-d.nokMap[dep]:
			return fmt.Errorf("dependency '%s' is not OK!", dep)
		case <-ctx.Done():
			return fmt.Errorf("waited for too long for dependency '%s': %w", dep, ctx.Err())
		}
	}
	return nil
}

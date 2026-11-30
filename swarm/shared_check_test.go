package swarm

import swarmstate "github.com/alexschlessinger/pollytool/swarm/internal/state"

func init() {
	swarmstate.FailOnSharedChange = true
}

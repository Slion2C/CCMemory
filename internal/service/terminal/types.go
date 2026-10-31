package terminal

import "agentrepo/internal/model"

// The canonical definitions live in internal/model. These aliases keep the
// launch manager, worker, bridge and their tests on the shared domain
// vocabulary while the packages are migrated; new code should use model
// directly.
type Launch = model.Launch
type Spec = model.Spec
type State = model.State
type LaunchError = model.LaunchError

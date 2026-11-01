package sessions

import "agentrepo/internal/model"

// The canonical definitions live in internal/model. These aliases keep the
// catalog, metadata store and their tests on the shared domain vocabulary
// while the packages are migrated; new code should use model directly.
type Session = model.Session
type Root = model.Root
type Annotation = model.Annotation
type History = model.History

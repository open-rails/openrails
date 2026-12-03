package boundary // want package:"links .*github.com/open-rails/user-intelligence/outbox"

import (
	_ "example.com/bridge" // want `links the AuthKit runtime \(example.com/bridge → github.com/open-rails/authkit/store\)`
	_ "github.com/open-rails/authkit/auth"
	_ "github.com/open-rails/authkit/store" // want `links the AuthKit runtime \(github.com/open-rails/authkit/store\)`
	_ "github.com/open-rails/helpers/notify"
	_ "github.com/open-rails/user-intelligence/notify" // want `links the User Intelligence runtime \(github.com/open-rails/user-intelligence/notify\)`
	_ "github.com/open-rails/user-intelligence/outbox" // want `links the User Intelligence runtime \(github.com/open-rails/user-intelligence/outbox\)`
)

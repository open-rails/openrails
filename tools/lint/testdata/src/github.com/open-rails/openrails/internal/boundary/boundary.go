package boundary // want package:"links .*github.com/open-rails/authkit/store"

import (
	_ "example.com/bridge" // want `links the AuthKit runtime \(example.com/bridge → github.com/open-rails/authkit/store\)`
	_ "github.com/open-rails/authkit/auth"
	_ "github.com/open-rails/authkit/store" // want `links the AuthKit runtime \(github.com/open-rails/authkit/store\)`
)

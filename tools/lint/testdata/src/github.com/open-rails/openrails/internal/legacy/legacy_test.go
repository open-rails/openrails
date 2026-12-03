package legacy

import (
	"testing"

	"github.com/sirupsen/logrus" // want `imports github.com/sirupsen/logrus`
)

func TestSend(t *testing.T) { logrus.Info("test") }

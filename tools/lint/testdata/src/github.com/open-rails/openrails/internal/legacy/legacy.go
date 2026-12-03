package legacy

import "github.com/sirupsen/logrus" // want `imports github.com/sirupsen/logrus: log through the injected`

func send() { logrus.Info("sent") }

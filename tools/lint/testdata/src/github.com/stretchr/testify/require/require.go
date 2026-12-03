package require

import (
	"time"

	"github.com/stretchr/testify/assert"
)

type TestingT interface{ Errorf(string, ...any) }

func Equal(t TestingT, expected, actual any, msgAndArgs ...any)        {}
func Equalf(t TestingT, expected, actual any, msg string, args ...any) {}
func NotEqual(t TestingT, expected, actual any, msgAndArgs ...any)     {}
func Exactly(t TestingT, expected, actual any, msgAndArgs ...any)      {}
func EqualValues(t TestingT, expected, actual any, msgAndArgs ...any)  {}

type Assertions struct{}

func New(t TestingT) *Assertions                                    { return &Assertions{} }
func (a *Assertions) Equal(expected, actual any, msgAndArgs ...any) {}

func Eventually(t TestingT, condition func() bool, waitFor, tick time.Duration, msgAndArgs ...any) {}
func Eventuallyf(t TestingT, condition func() bool, waitFor, tick time.Duration, msg string, args ...any) {
}
func EventuallyWithT(t TestingT, condition func(*assert.CollectT), waitFor, tick time.Duration, msgAndArgs ...any) {
}
func Never(t TestingT, condition func() bool, waitFor, tick time.Duration, msgAndArgs ...any) {}

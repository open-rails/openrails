package require

type TestingT interface{ Errorf(string, ...any) }

func Equal(t TestingT, expected, actual any, msgAndArgs ...any)        {}
func Equalf(t TestingT, expected, actual any, msg string, args ...any) {}
func NotEqual(t TestingT, expected, actual any, msgAndArgs ...any)     {}
func Exactly(t TestingT, expected, actual any, msgAndArgs ...any)      {}
func EqualValues(t TestingT, expected, actual any, msgAndArgs ...any)  {}

type Assertions struct{}

func New(t TestingT) *Assertions                                    { return &Assertions{} }
func (a *Assertions) Equal(expected, actual any, msgAndArgs ...any) {}

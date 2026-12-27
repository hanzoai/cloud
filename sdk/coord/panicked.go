package coord

import "fmt"

// panicked is a read that panicked, as the error its readers get.
type panicked struct{ v any }

func (p *panicked) Error() string { return fmt.Sprintf("coord: the read panicked: %v", p.v) }

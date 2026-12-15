//go:build !race

package script_test

import "time"

func regexBombBudget() time.Duration { return 3 * time.Second }

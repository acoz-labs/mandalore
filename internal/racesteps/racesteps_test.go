package racesteps

import "testing"

func TestRaceStepsCoverEverySplitPackage(t *testing.T) {
	for pkg := range split {
		t.Run(pkg, func(t *testing.T) { Check(t, pkg) })
	}
}

package internal

import (
	"testing"

	"github.com/ttab/elephantine/test"
)

func TestReferenceUUIDForURI(t *testing.T) {
	test.Equalf(t, "139113ac-e4e1-5407-9a90-3e941ee50bd1",
		referenceUUIDForURI("core://user/anna").String(),
		"uuidv5 of a user uri in the URL namespace")
}

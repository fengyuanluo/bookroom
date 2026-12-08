package library

import "bookroom/internal/model"

// NormalizeISBN validates an ISBN-10 or ISBN-13 (hyphens and spaces allowed) and returns it as ISBN-13.
func NormalizeISBN(s string) (string, bool) {
	return model.NormalizeISBN(s)
}

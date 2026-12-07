// Package all side-effect imports every enabled metadata provider plugin batch so they register at startup.
package all

import (
	_ "bookroom/internal/scrape/providers/douban"
	_ "bookroom/internal/scrape/providers/googlebooks"
	_ "bookroom/internal/scrape/providers/hardcover"
	_ "bookroom/internal/scrape/providers/openlibrary"
	_ "bookroom/internal/scrape/providers/xiaoshuohub"
)

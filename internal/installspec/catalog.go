package installspec

// CatalogURL is where the built-in connector list is read from. The Makefile
// catalog target reads this line, so keep it a plain const on one line.
const CatalogURL = "https://raw.githubusercontent.com/FyrmForge/stackr-connectors/master/catalog.yml"

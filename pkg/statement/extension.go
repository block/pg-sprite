package statement

import (
	"errors"
	"fmt"

	pganalyze "github.com/pganalyze/pg_query_go/v6"
)

// ExtensionSpec is what a CREATE EXTENSION declares: the extension's name
// and, when the statement names them, the schema it is installed in and the
// version it is installed at. An empty Schema or Version means the statement
// leaves it to the server: the schema to the extension's control file or the
// session's creation schema, and the version to the extension's default.
type ExtensionSpec struct {
	Name    string
	Schema  string
	Version string
}

// ErrExtensionOption means a CREATE EXTENSION carries an option the engine
// does not run, such as CASCADE, which installs every extension the named
// one requires without the file declaring them, or an option it gives twice.
var ErrExtensionOption = errors.New("unsupported extension option")

// Extension returns the extension a CREATE EXTENSION creates, as the
// statement declared it; the zero value for every other statement.
func (s Statement) Extension() ExtensionSpec { return s.extension }

// createdExtension reads what a CREATE EXTENSION declares and whether it
// says IF NOT EXISTS. err is ErrExtensionOption for CASCADE, an option given
// twice, or an option other than SCHEMA and VERSION.
func createdExtension(create *pganalyze.CreateExtensionStmt) (ExtensionSpec, bool, error) {
	spec := ExtensionSpec{Name: create.GetExtname()}
	seen := map[string]bool{}
	for _, node := range create.GetOptions() {
		def := node.GetDefElem()
		name := def.GetDefname()
		if seen[name] {
			return ExtensionSpec{}, false, fmt.Errorf("%w: %s is given more than once", ErrExtensionOption, extensionOptionName(name))
		}
		seen[name] = true
		switch name {
		case "schema":
			spec.Schema = def.GetArg().GetString_().GetSval()
		case "new_version":
			spec.Version = def.GetArg().GetString_().GetSval()
		case "cascade":
			return ExtensionSpec{}, false, fmt.Errorf(
				"%w: CASCADE installs the extensions this one requires without the file declaring them; declare each in its own file and converge it first",
				ErrExtensionOption)
		default:
			return ExtensionSpec{}, false, fmt.Errorf("%w: %s", ErrExtensionOption, extensionOptionName(name))
		}
	}
	if spec.Name == "" {
		return ExtensionSpec{}, false, fmt.Errorf("%w: the statement names no extension", ErrExtensionOption)
	}
	return spec, create.GetIfNotExists(), nil
}

// extensionOptionName spells an option as a CREATE EXTENSION writes it.
func extensionOptionName(defname string) string {
	switch defname {
	case "schema":
		return "SCHEMA"
	case "new_version":
		return "VERSION"
	case "cascade":
		return "CASCADE"
	default:
		return defname
	}
}

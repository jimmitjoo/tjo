package data

// Models holds all application data models.
// Add your models here after generating them with: tjo make model <name>
type Models struct {
	// Add model fields here, e.g.:
	// Users UserModel
}

// New creates the application's models, each holding db.
// Returns the Models and any error that occurred during setup.
func New(db DB) (Models, error) {
	return Models{}, nil
}

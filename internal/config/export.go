package config

// CheckExportDestination protects a newer state file from being overwritten.
// Both stdout and file exports use MarshalState to check the source schema.
// They allow recovery of state with validation warnings, so only ordinary
// saves run the additional validation in CheckSave.
func CheckExportDestination(path string) error {
	return checkSchemaDowngrade(path)
}

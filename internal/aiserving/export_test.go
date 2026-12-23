package aiserving

// OnSave returns rt with a function that is called after each journal write.
func OnSave(rt Runtime, saved func()) Runtime {
	rt.saved = saved
	return rt
}

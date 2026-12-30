package config

// LocalStoreConfigured reports whether the built-in filesystem store is asked
// for, whether or not it may be mounted.
func (c *Config) LocalStoreConfigured() bool {
	return c.StorageProvider == "local" && c.StoragePath != ""
}

// LocalStoreRefused reports whether the built-in filesystem store is asked for
// without StorageAllowLocal, in which case storage is not served at all.
func (c *Config) LocalStoreRefused() bool {
	return c.LocalStoreConfigured() && !c.StorageAllowLocal
}

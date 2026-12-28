package utilities

import "time"

// ShutdownGrace is how long the server gives what is in flight to finish once it is told to stop:
// open HTTP requests, and a queue handler's running batch.
const ShutdownGrace = time.Minute

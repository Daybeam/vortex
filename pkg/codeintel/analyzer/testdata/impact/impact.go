package impact

// Chain: Top → Mid → Bottom (3-level call chain for depth/direction testing)

func Top() string  { return Mid() }
func Mid() string  { return Bottom() }
func Bottom() string { return "end" }

// Fan-in: Caller1 and Caller2 both call Target
func Target() string  { return "target" }
func Caller1() string { return Target() }
func Caller2() string { return Target() }

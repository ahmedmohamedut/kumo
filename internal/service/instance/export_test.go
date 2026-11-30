package instance

// AllocateIP exposes the allocator to the external tests, which drive it
// with tables of cursors and taken addresses.
var AllocateIP = allocateIP

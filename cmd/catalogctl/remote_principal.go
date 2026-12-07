// Remote workflows share full principal bindings without sharing credential storage.
package main

// remotePrincipal reuses the existing complete caller-identity type.
type remotePrincipal = importPrincipal

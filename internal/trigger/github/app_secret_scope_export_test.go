package github

// The discovery tests run outside this package, because their fake App store
// uses the store package's scope check and the store package imports this one.
// These aliases give them the two private values they need.
var SecretScopeTestKey = appTestKey

const SecretScopeTestLifecycleMarker = pullRequestLifecycleMarker

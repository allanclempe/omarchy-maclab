package sets

// Trial names the sets on trial: each is frozen and loads by name, so a
// Compare that names it (lab compare --bench) runs it on both systems, but
// none is the current or the newest set, so no Performance run, macOS
// result or figure takes it on its own. A set leaves trial by leaving this
// list, which changes no set.
var Trial = map[string]bool{"bench-4": true}

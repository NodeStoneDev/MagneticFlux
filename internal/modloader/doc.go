// Package modloader builds deterministic closure descriptors for the three
// mod-loader namespaces: Fabric, Forge and NeoForge.
//
// A descriptor does not depend on a clock, a random source or the order in
// which an upstream manifest lists its libraries. Selection is exposed
// separately from closure construction so that a caller can apply its own
// reachability filter (or use the bundled Client, which probes installers)
// before building seeds.
//
// The returned descriptors are inputs to the NCP packer. Each file's Path is
// derived from its normalized URL by internal/norm, and Files are deduplicated
// and sorted according to the NCP deterministic-packaging policy.
package modloader

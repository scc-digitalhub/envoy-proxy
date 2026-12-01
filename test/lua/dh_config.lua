-- Config for the Lua unit tests: the test environment's values (envs/test.yaml)
-- plus test_hooks, which no rendered config ever sets.
return {
    proxy_endpoint = "proxy.test",
    public_scheme = "https",
    local_domain = "test-ns",
    cors_exact_origins = { "http://console.test" },
    cors_origin_prefixes = { "http://localhost:" },
    whitelisted_hosts = { "kubeai" },
    debug = false,
    test_hooks = true,
}

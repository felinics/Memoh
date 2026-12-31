// Mutually exclusive OSS test shards. Packages that match neither pattern belong to `rest`.
export const e2ePackages = /^github\.com\/felinics\/memoh\/v2\/(server\/e2e|server\/cmd\/seed)(\/|$)/;
export const policyJobsPackages = /^github\.com\/felinics\/memoh\/v2\/(server\/policy|server\/kernel\/jobs)(\/|$)/;

// `./...` skips directories that start with an underscore.
export const templatePatterns = [
  "./server/domains/_template",
  "./server/domains/_template/public",
  "./server/domains/_template/internal/...",
];

export const shards = {
  e2e: (pkg) => e2ePackages.test(pkg),
  "policy-jobs": (pkg) => policyJobsPackages.test(pkg),
  rest: (pkg) => !e2ePackages.test(pkg) && !policyJobsPackages.test(pkg),
};

// The regions the region picker offers. aws-local keeps no list of regions:
// a request signed for any region name works, so these are the real ones, plus
// the default region when it isn't among them.

export const regions = [
  "us-east-1", "us-east-2", "us-west-1", "us-west-2",
  "af-south-1",
  "ap-east-1", "ap-south-1", "ap-south-2", "ap-southeast-1", "ap-southeast-2", "ap-southeast-3", "ap-southeast-4", "ap-northeast-1", "ap-northeast-2", "ap-northeast-3",
  "ca-central-1",
  "eu-central-1", "eu-central-2", "eu-west-1", "eu-west-2", "eu-west-3", "eu-north-1", "eu-south-1", "eu-south-2",
  "il-central-1", "me-south-1", "me-central-1", "sa-east-1",
];

/** The regions to offer: the list, with the one in use added if it isn't there. */
export function regionOptions(current: string): string[] {
  return regions.includes(current) ? regions : [...regions, current].sort();
}

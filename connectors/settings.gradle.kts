// Turgon's Camel/Java connectors: the SDK that serves the connector
// protocol (proto/turgon/connector/v1) to a Turgon worker, and the
// connectors built on it. Each runs as a sidecar next to the worker.
rootProject.name = "turgon-connectors"

include("sdk", "sap-ecc", "sap-ecc-fake", "powerbi-export", "powerbi-fake", "shopify", "shopify-fake", "stripe", "stripe-fake", "dynamics-ax", "dynamics-ax-fake", "mainframe", "mainframe-fake")
// The module turgon legacy translate writes for pkg/legacy's PRICECALC: built
// so the generator's Java compiles and its tests pass.
include("legacy-pricecalc")

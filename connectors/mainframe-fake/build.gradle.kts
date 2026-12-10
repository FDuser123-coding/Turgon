// A fake mainframe for tests and demos: CICS and IBM i programs answered
// from memory through an in-process transport. Never part of the production
// image; the demo distribution adds it to the class path.
plugins {
    `java-library`
    application
}

dependencies {
    api(project(":mainframe"))
}

application {
    mainClass.set("dev.turgon.connector.sdk.ConnectorServer")
    applicationName = "turgon-connector-mainframe-demo"
}

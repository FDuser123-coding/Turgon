plugins {
    `java-library`
    application
}

dependencies {
    api(project(":sdk"))
    testImplementation(project(":dynamics-ax-fake"))
}

application {
    mainClass.set("dev.turgon.connector.sdk.ConnectorServer")
    applicationName = "turgon-connector-dynamics-ax"
}

// Translated from cobol/PRICECALC.cbl by turgon legacy translate: review REVIEW.md first.
plugins {
    `java-library`
    application
}

dependencies {
    api(project(":sdk"))
    // The mainframe connector's copybook codec: records are checked
    // against the program's own copybook.
    implementation(project(":mainframe"))
}

application {
    mainClass.set("dev.turgon.connector.sdk.ConnectorServer")
    applicationName = "turgon-connector-legacy-pricecalc"
}

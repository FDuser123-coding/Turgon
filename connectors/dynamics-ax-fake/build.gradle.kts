// A fake Dynamics AX 2012 AIF HTTP endpoint for tests and demos: the
// SalesOrderService's create, find and delete, answered from memory. Never
// part of the production image.
plugins {
    `java-library`
    application
}

application {
    mainClass.set("dev.turgon.connector.dynamicsax.fake.FakeAx")
    applicationName = "turgon-fake-dynamics-ax"
}

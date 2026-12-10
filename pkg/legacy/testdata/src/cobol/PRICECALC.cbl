       IDENTIFICATION DIVISION.
       PROGRAM-ID. PRICECALC.
      * Prices a line: 5% off from 100 pieces, rounded to the cent.
       DATA DIVISION.
       LINKAGE SECTION.
       01  PRICE-PARM.
           05  QTY                PIC S9(5) COMP-3.
           05  UNIT-PRICE         PIC S9(7)V99 COMP-3.
           05  LINE-TOTAL         PIC S9(9)V99 COMP-3.
           05  RC                 PIC XX.
       PROCEDURE DIVISION USING PRICE-PARM.
           IF QTY NOT > 0
              MOVE '08' TO RC
              GOBACK
           END-IF.
           IF QTY >= 100
              COMPUTE LINE-TOTAL ROUNDED = QTY * UNIT-PRICE * 0.95
           ELSE
              COMPUTE LINE-TOTAL ROUNDED = QTY * UNIT-PRICE
           END-IF.
           MOVE '00' TO RC.
           GOBACK.

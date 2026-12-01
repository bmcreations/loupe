package dev.bmcreations.loupe.ci;

import android.app.Activity;
import android.os.Bundle;
import android.view.Gravity;
import android.view.View;
import android.widget.Button;
import android.widget.LinearLayout;
import android.widget.TextView;

/** A label reading "Ready" and a button that turns it into "Tapped". */
public class MainActivity extends Activity {
    @Override
    protected void onCreate(Bundle state) {
        super.onCreate(state);
        LinearLayout root = new LinearLayout(this);
        root.setOrientation(LinearLayout.VERTICAL);
        root.setGravity(Gravity.CENTER);

        final TextView label = new TextView(this);
        label.setText("Ready");
        label.setTextSize(32);
        root.addView(label);

        Button button = new Button(this);
        button.setText("Tap me");
        button.setAllCaps(false);
        button.setOnClickListener(new View.OnClickListener() {
            @Override
            public void onClick(View v) {
                label.setText("Tapped");
            }
        });
        root.addView(button);

        setContentView(root);
    }
}

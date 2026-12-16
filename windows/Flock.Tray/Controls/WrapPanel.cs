using Microsoft.UI.Xaml;
using Microsoft.UI.Xaml.Controls;
using Windows.Foundation;

namespace Flock.Tray.Controls;

/// <summary>
/// Lays its children out side by side and continues on the next line when they don't fit the width
/// it is given. WinUI has no such panel, and a row of buttons must keep its whole labels in every
/// language: a longer translation wraps instead of being clipped by the pane.
/// </summary>
public sealed class WrapPanel : Panel
{
    public static readonly DependencyProperty SpacingProperty = DependencyProperty.Register(
        nameof(Spacing), typeof(double), typeof(WrapPanel), new PropertyMetadata(8d, OnSpacingChanged));

    /// <summary>The lines the measure found, so the arrange lays out the same ones.</summary>
    private List<List<UIElement>>? measured;

    /// <summary>The width the measure had, to lay the same lines out unless the arrange changed it.</summary>
    private double measuredWidth;

    /// <summary>The room between two children, and between two lines.</summary>
    public double Spacing
    {
        get => (double)GetValue(SpacingProperty);
        set => SetValue(SpacingProperty, value);
    }

    private static void OnSpacingChanged(DependencyObject sender, DependencyPropertyChangedEventArgs args)
    {
        ((WrapPanel)sender).InvalidateMeasure();
    }

    protected override Size MeasureOverride(Size availableSize)
    {
        var width = availableSize.Width;
        foreach (var child in Children)
        {
            // A child wider than its line gets that whole line; the next one starts below it.
            child.Measure(new Size(width, availableSize.Height));
        }
        double widest = 0, height = 0;
        measuredWidth = width;
        measured = Lines(width);
        foreach (var line in measured)
        {
            widest = Math.Max(widest, LineWidth(line));
            height += (height > 0 ? Spacing : 0) + LineHeight(line);
        }
        return new Size(double.IsInfinity(width) ? widest : Math.Min(widest, width), height);
    }

    protected override Size ArrangeOverride(Size finalSize)
    {
        if (measured is null || measuredWidth != finalSize.Width)
        {
            measured = Lines(finalSize.Width);
        }
        double y = 0;
        foreach (var line in measured)
        {
            var height = LineHeight(line);
            double x = 0;
            foreach (var child in line)
            {
                // The line's height, so a child centers itself against a taller neighbour.
                child.Arrange(new Rect(x, y, child.DesiredSize.Width, height));
                x += child.DesiredSize.Width + Spacing;
            }
            y += height + Spacing;
        }
        return new Size(finalSize.Width, Math.Max(0, y - Spacing));
    }

    /// <summary>The children line by line: those that fit the width side by side.</summary>
    private List<List<UIElement>> Lines(double width)
    {
        List<List<UIElement>> lines = [];
        List<UIElement>? line = null;
        // The width the line's children take so far, the spacing after the last one included.
        double x = 0;
        foreach (var child in Children)
        {
            var childWidth = child.DesiredSize.Width;
            if (line is null || x + childWidth > width)
            {
                line = [];
                lines.Add(line);
                x = 0;
            }
            line.Add(child);
            x += childWidth + Spacing;
        }
        return lines;
    }

    private double LineWidth(List<UIElement> line) =>
        line.Sum(child => child.DesiredSize.Width) + (Spacing * Math.Max(0, line.Count - 1));

    private static double LineHeight(List<UIElement> line) =>
        line.Max(child => child.DesiredSize.Height);
}
